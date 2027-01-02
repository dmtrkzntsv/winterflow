package cli

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	appagent "winterflow/internal/app/agent"
	agentruntime "winterflow/internal/app/agent/runtime"
	"winterflow/internal/app/web"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/serverstate"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/grpc/proto"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/guard"
	"winterflow/pkg/logger"
)

const (
	// consoleSource owns the local UI's problems on the agent's board.
	consoleSource      = "console"
	problemConsole     = "console.running"
	problemConsoleCert = "console.certificate"
	problemConsolePort = "console.port"
	// fileSection is where the settings pages show what the environment does.
	fileSection = "file"

	consoleRetryMax = 10 * time.Minute
	// consoleSteady is how long the UI has to run before a failure is tried
	// again quickly, and consoleBugSteady the same for a panic: longer than
	// most of the core's own timers, so that a bug in one of them does not end
	// the UI every few minutes for good.
	consoleSteady    = time.Minute
	consoleBugSteady = 2 * time.Hour
	// consoleStop bounds the requests' end, consoleClose the database's.
	consoleStop  = 10 * time.Second
	consoleClose = 3 * time.Second
)

// consoleRetry is the first pause before a UI that isn't running is tried again.
// A variable for the tests.
var consoleRetry = 5 * time.Second

// console is the local UI of a server connected to Winterflow cloud, beside its
// agent, or the UI of one that left the cloud, which is a standalone's. Nothing
// that goes wrong with it ends the agent: it is a problem on the board and is
// tried again. The API stays when only its listener broke. After a panic it
// goes as a whole, since what was half done stays so, and the next attempt
// makes a new one. The commands it sent to the agent go on.
//
// The API records the server's history, so it runs before there is a
// certificate or a port, and with WEB_PORT=0, which leaves out only those.
type console struct {
	cfg *config.ServerConfig
	rt  *agentruntime.Runtime
	log *logger.Logger

	retry, retryMax time.Duration
	listen          func(network, address string) (net.Listener, error)
	agent           appagent.CommandRunner // takes the commands
	cloud           func() model.CloudState
	command         string // makes a recovery key on this server
	// lock makes sure that no other process runs this server, until the function
	// it answers; nil when that is known. Without it the database stays closed.
	lock    func() (release func(), err error)
	release func() // what lock answered, or nil
	// before runs first, and the UI only when it answers true; nil for nothing.
	before func(ctx context.Context) bool
	// closing is closed once the database of an API that was dropped is.
	closing <-chan struct{}

	mu     sync.Mutex
	failed string        // why there is no API, for people
	api    *consoleAPI   // nil until it is wired; only run's goroutine sets it
	on     bool          // it is listening
	holder *cert.Console // nil without TLS, or before there is a certificate
}

// consoleAPI is the wired API. Everything of it runs under ctx, which ends with
// errConsoleBug as its cause when a part of it panics.
type consoleAPI struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	deps   *bootstrap.Deps
	srv    *http.Server
	bus    bus.Bus // its own: the next API gets a new one
	// serverID is this server's id in the API's database.
	serverID string
	// closed is closed once the database is, after ctx's end.
	closed <-chan struct{}
}

func newConsole(cfg *config.ServerConfig, rt *agentruntime.Runtime, log *logger.Logger) *console {
	return &console{cfg: cfg, rt: rt, log: log, retry: consoleRetry, retryMax: consoleRetryMax, listen: net.Listen, agent: rt.Dispatcher}
}

// event is the agent's EventSink for the local UI. While there is none the event
// is dropped: a new one is told the state when it is wired.
func (c *console) event(kind bus.EventKind, payload []byte) error {
	c.mu.Lock()
	if c.api == nil || c.api.ctx.Err() != nil {
		c.mu.Unlock()
		return nil
	}
	ctx, b, serverID := c.api.ctx, c.api.bus, c.api.serverID
	c.mu.Unlock()
	defer guard.Recover(ctx)
	return b.Publish(ctx, c.cfg.GetBusEventsQueue(), bus.EventMessage{ServerID: serverID, Kind: kind, Payload: payload})
}

// start runs the local UI until ctx is done, and closes the channel it answers
// once it has ended.
func (c *console) start(ctx context.Context) <-chan struct{} {
	c.reportEnv()
	c.rt.SetConsole(c.info)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.run(ctx)
	}()
	return done
}

// reportEnv puts what is wrong with the web variables on the board, which logs
// it too.
func (c *console) reportEnv() {
	warn := func(id, msg string) {
		c.rt.Board.Set(consoleSource, command.Problem{ID: id, Section: fileSection, Severity: command.SeverityWarning, Message: msg})
	}
	for _, msg := range c.cfg.WebEnvWarnings() {
		name, _, _ := strings.Cut(msg, " ") // each starts with its variable
		warn("env."+name, msg)
	}
	if msg := c.cfg.GetWebPort().Problem; msg != "" {
		warn(problemConsolePort, msg)
	}
}

// info is what recovery.list says of the local UI.
func (c *console) info() command.ConsoleInfo {
	c.mu.Lock()
	on, holder := c.on, c.holder
	c.mu.Unlock()
	if !on {
		return command.ConsoleInfo{URLs: []string{}, Command: c.command}
	}
	out := command.ConsoleInfo{Enabled: true, URLs: consoleURLs(c.cfg), Command: c.command}
	if holder != nil {
		out.Fingerprint = holder.Fingerprint()
	}
	return out
}

func (c *console) setOn(on bool) {
	c.mu.Lock()
	c.on = on
	c.mu.Unlock()
}

// errConsoleBug: a part of it panicked.
var errConsoleBug = errors.New("The local UI isn't running because of an error in Winterflow. It is started again by itself. The log has the details.")

// steady says whether an attempt that ended with err ran long enough to begin
// again with the shortest wait.
func steady(ran time.Duration, err error) bool {
	if errors.Is(err, errConsoleBug) {
		return ran >= consoleBugSteady
	}
	return ran >= consoleSteady
}

// onAgent runs the local UI's commands for as long as the agent runs, whatever
// becomes of the UI meanwhile: one that is cut can leave an app half stopped. A
// command that did not begin before the UI ended doesn't any more.
type onAgent struct {
	ctx   context.Context // the agent's
	agent appagent.CommandRunner
}

func (o onAgent) Dispatch(ctx context.Context, req *proto.RequestEnvelope) *proto.ResponseEnvelope {
	if ctx.Err() != nil {
		return &proto.ResponseEnvelope{RequestId: req.GetRequestId(), Type: req.GetType(), Base: &proto.BaseResponse{
			ResponseCode: proto.ResponseCode_RESPONSE_CODE_SERVER_ERROR, Detail: "The local UI ended before this command started."}}
	}
	return o.agent.Dispatch(o.ctx, req)
}

// bug logs a panic.
func (c *console) bug(p any, stack []byte) {
	c.log.Error("the local UI panicked", "panic", p, "stack", string(stack))
}

func (c *console) run(ctx context.Context) {
	defer func() {
		c.drop(nil)
		if c.release != nil {
			c.release()
		}
	}()
	wait := c.retry
	if c.before != nil {
		for {
			ready, bug := c.first(ctx)
			if !bug {
				if !ready {
					return
				}
				break
			}
			c.refused(errConsoleBug.Error())
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			wait = min(wait*2, c.retryMax)
		}
		wait = c.retry
	}
	var logged time.Time
	for {
		started := time.Now()
		err := c.attempt(ctx)
		if ctx.Err() != nil {
			return
		}
		c.refused(err.Error())
		if errors.Is(err, errConsoleBug) {
			c.drop(err)
		}
		if c.cfg.IsDisconnected() && time.Since(logged) >= refusalEvery {
			// Without the cloud only the log says it.
			if !logged.IsZero() {
				c.log.Error(err.Error())
			}
			logged = time.Now()
		}
		if steady(time.Since(started), err) {
			wait = c.retry
		}
		var broken <-chan struct{} // the API, which goes on recording meanwhile
		if c.api != nil {
			broken = c.api.ctx.Done()
		}
		select {
		case <-ctx.Done():
			return
		case <-broken:
		case <-time.After(wait):
		}
		wait = min(wait*2, c.retryMax)
	}
}

// first is before, and whether it panicked.
func (c *console) first(ctx context.Context) (ready, bug bool) {
	defer func() {
		if p := recover(); p != nil {
			c.bug(p, debug.Stack())
			ready, bug = false, true
		}
	}()
	return c.before(ctx), false
}

// refused notes why there is no API, and puts it on the board, which logs it
// when it changes.
func (c *console) refused(why string) {
	c.mu.Lock()
	c.failed = why
	c.mu.Unlock()
	c.rt.Board.Set(consoleSource, command.Problem{
		ID: problemConsole, Section: fileSection, Severity: command.SeverityError, Message: why,
	})
}

// database is the server's database, or why it is not open.
func (c *console) database() (*bootstrap.Database, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.api != nil && c.api.ctx.Err() == nil {
		return c.api.deps.Database, ""
	}
	return nil, cmp.Or(c.failed, "Winterflow is still opening this server's database.")
}

// drop ends the API with every connection to it, and waits for its database to
// be closed, for a while: the next one opens the same file, and only then.
func (c *console) drop(cause error) {
	if c.api == nil {
		return
	}
	c.api.cancel(cause)
	_ = c.api.srv.Close()
	c.closing = c.api.closed
	select {
	case <-c.closing:
	case <-time.After(consoleClose):
	}
	c.mu.Lock()
	c.api = nil
	c.mu.Unlock()
}

// attempt gets the local UI running and answers once ctx is done or it can't
// go on, with a text for people.
func (c *console) attempt(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil {
			c.bug(p, debug.Stack())
			err = errConsoleBug
		}
	}()
	serverID, err := c.serverID()
	if err != nil {
		return err
	}
	if serverID == "" {
		return errors.New("The local UI isn't running: this server's id is missing from its settings, from its certificate and from hub.json in the agent's data folder. Check that the disk with its data is mounted. If it is, connect the server to Winterflow cloud again.")
	}
	if c.api != nil && c.api.ctx.Err() != nil { // since the last attempt
		return errConsoleBug
	}
	if c.api == nil {
		if err := c.open(ctx, serverID); err != nil {
			return err
		}
	}
	if c.cfg.GetWebPort().Port == 0 {
		return c.record(ctx)
	}
	if c.cfg.WebTLS() && c.holder == nil {
		if err := c.loadCert(); err != nil {
			return fmt.Errorf("The local UI isn't running: its certificate can't be used: %s", certText(err))
		}
	}
	ln, err := c.listen("tcp", c.cfg.GetWebListenAddr())
	if err != nil {
		return errors.New(c.listenFailure(err))
	}
	defer ln.Close()
	return c.serve(ctx, ln)
}

// serverID is this server's id, "" when it isn't known.
func (c *console) serverID() (string, error) {
	if !c.cfg.IsDisconnected() {
		return appagent.ConnectedServerID(c.cfg), nil
	}
	// Not AGENT_ID, which may be another one's now.
	d, err := serverstate.ReadDisconnected(c.cfg.GetAgentDataDir())
	if err != nil || d == nil {
		return "", fmt.Errorf("The local UI isn't running: %s can't be read: %v", serverstate.DisconnectedFile, err)
	}
	return d.ServerID, nil
}

// take makes sure that no other process runs this server.
func (c *console) take() error {
	if c.lock == nil {
		return nil
	}
	release, err := c.lock()
	if err != nil {
		return fmt.Errorf("whether another Winterflow uses its database can't be checked: %w", err)
	}
	c.lock, c.release = nil, release
	return nil
}

// open wires the API with the server's database, once nobody else has it.
func (c *console) open(ctx context.Context, serverID string) error {
	what := "The local UI isn't running"
	if c.cfg.GetWebPort().Port == 0 {
		what = "This server's history isn't recorded"
	}
	if c.closing != nil {
		select {
		case <-c.closing:
			c.closing = nil
		default:
			return fmt.Errorf("%s: its database is still being closed after an error in Winterflow. It is tried again by itself.", what)
		}
	}
	if err := c.take(); err != nil {
		return fmt.Errorf("%s: %s", what, sentence(err.Error()))
	}
	err := c.wire(ctx, serverID)
	if err != nil && !errors.Is(err, errConsoleBug) {
		// Whole: it says which files there are and what to do.
		return fmt.Errorf("%s: its database can't be used: %s", what, sentence(err.Error()))
	}
	return err
}

// record is serve for WEB_PORT=0: nothing listens.
func (c *console) record(ctx context.Context) error {
	c.rt.Board.Clear(consoleSource, problemConsole)
	c.log.Info("WEB_PORT=0 switches the local UI off. This server's history is still recorded.")
	<-c.api.ctx.Done()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return context.Cause(c.api.ctx)
}

// loadCert gets the certificate. Trouble with one that can still be served is
// only a warning, now and later.
func (c *console) loadCert() error {
	var first error
	loading := true
	// Without a folder in the settings it is the one this runs in, as for the
	// agent's certificate.
	holder, err := cert.NewConsole(cmp.Or(c.cfg.GetHubCertDir(), "."), func(err error) {
		if loading {
			first = err
			return
		}
		c.reportCert(err)
	})
	loading = false
	if err != nil {
		return err
	}
	c.reportCert(first)
	c.mu.Lock()
	c.holder = holder
	c.mu.Unlock()
	return nil
}

func (c *console) reportCert(err error) {
	if err == nil {
		c.rt.Board.Clear(consoleSource, problemConsoleCert)
		return
	}
	c.rt.Board.Set(consoleSource, command.Problem{ID: problemConsoleCert, Section: fileSection, Severity: command.SeverityWarning,
		Message: "There is a problem with the local UI's certificate: " + certText(err)})
}

func certText(err error) string {
	return sentence(command.ExternalText(strings.TrimPrefix(err.Error(), "local UI certificate: ")))
}

func sentence(s string) string { return strings.TrimSuffix(s, ".") + "." }

// listenFailure does not quote the address: a misplaced line could put a
// secret there.
func (c *console) listenFailure(err error) string {
	port := c.cfg.GetWebPort().Port
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return fmt.Sprintf("The local UI isn't running: port %d is already taken by another program. Free it, or set WEB_PORT to another one.", port)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Sprintf("The local UI isn't running: it has no permission to use port %d. Set WEB_PORT to one above 1023.", port)
	}
	return "The local UI isn't running: it can't listen on the address in WEB_LISTEN_ADDR."
}

// wire builds the API, with a bridge that hands its commands to the agent. What
// a failed or panicked attempt started ends with it, but for the commands that
// the agent runs already. Their answers go to the old bus, where nobody listens.
//
// Whatever became of an API before it, the new one is told at once what the
// agent can do and how everything is. Its subscriptions are there by then, and
// the features come first: without them it would take the agent for an old one.
func (c *console) wire(ctx context.Context, serverID string) (err error) {
	agent := onAgent{ctx: ctx, agent: c.agent}
	if !c.cfg.IsDisconnected() {
		agent.agent = appagent.NewLocalRunner(c.agent)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	ctx = guard.With(ctx, func(p any, stack []byte) {
		c.bug(p, stack)
		cancel(errConsoleBug)
	})
	done := false
	defer func() {
		if context.Cause(ctx) == errConsoleBug {
			err = errConsoleBug
		}
		if !done {
			cancel(nil)
		}
	}()
	b := membus.NewBus(c.log)
	if err := appagent.NewInProcessBridge(b, c.cfg, agent, c.log).Start(ctx); err != nil {
		return err
	}
	api := &consoleAPI{ctx: ctx, cancel: cancel, bus: b, serverID: serverID}
	if c.cfg.IsDisconnected() {
		if api.deps, err = bootstrap.BootstrapLocal(ctx, c.rt, b, c.cfg, c.log); err != nil {
			return err
		}
		api.closed = api.deps.Database.CloseAfter(ctx)
		api.srv = web.NewDisconnectedServer(ctx, api.deps)
	} else {
		api.deps, err = bootstrap.BootstrapConsole(ctx, bus.Bus(b), bootstrap.ConsoleInput{
			Cfg: c.cfg, ServerID: serverID, Keys: c.rt.RecoveryKeys, CloudState: c.cloud, SameConnection: c.rt.SameConnection, Log: c.log, Command: c.command,
			SetHistory: c.rt.Dispatcher.SetHistory, AlertRules: c.rt.AlertRules,
			Vars: func() (sharedvars.Snapshot, error) {
				in, err := c.rt.Orchestrator.SharedSnapshot()
				return sharedvars.SnapshotOf(serverID, in), err
			},
		})
		if err != nil {
			return err
		}
		api.closed = api.deps.Console.Closed
		api.srv = web.NewConsoleServer(ctx, api.deps)
	}
	if err := bootstrap.PublishCapabilities(ctx, b, c.cfg, serverID, c.rt); err != nil {
		return err
	}
	done = true
	c.mu.Lock()
	c.api = api
	c.mu.Unlock()
	c.rt.Announce()
	if c.cfg.IsDisconnected() {
		bootstrap.StartLocal(ctx, api.deps)
	}
	return nil
}

// serve answers on ln until ctx is done, then ends what is open.
func (c *console) serve(ctx context.Context, ln net.Listener) error {
	api := c.api
	ln = web.LimitConsole(ln)
	ended := make(chan error, 1)
	var look <-chan time.Time
	if c.holder != nil {
		ticker := time.NewTicker(cert.ConsoleLook)
		defer ticker.Stop()
		look = ticker.C
		api.srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: c.holder.GetCertificate}
		guard.Go(api.ctx, func() { ended <- api.srv.ServeTLS(ln, "", "") })
	} else {
		guard.Go(api.ctx, func() { ended <- api.srv.Serve(ln) })
	}
	c.setOn(true)
	defer c.setOn(false)
	c.rt.Board.Clear(consoleSource, problemConsole)
	c.log.Info("The local UI is running.", "addresses", consoleURLs(c.cfg))
	for {
		select {
		case <-api.ctx.Done():
			if ctx.Err() == nil { // a panic: run drops it
				return context.Cause(api.ctx)
			}
			stop, cancel := context.WithTimeout(context.Background(), consoleStop)
			defer cancel()
			if api.srv.Shutdown(stop) != nil {
				_ = api.srv.Close()
			}
			return ctx.Err()
		case err := <-ended:
			return fmt.Errorf("The local UI isn't running: it stopped answering: %s", sentence(command.ExternalText(err.Error())))
		case <-look:
			c.holder.Look()
		}
	}
}
