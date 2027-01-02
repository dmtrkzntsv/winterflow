package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/agentsettings"
	dockercompose "winterflow/internal/infra/orchestrator/docker_compose"
	"winterflow/internal/infra/transport/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/fsutil"
	"winterflow/pkg/logger"
)

const (
	// The tunnel folder's files, both 0600: the service's state (the token
	// in it is ciphertext) and the plain token cloudflared reads.
	tunnelFileName  = "tunnel.json"
	tunnelTokenName = "token"

	tunnelProblemSource     = "tunnel"
	problemTunnelStart      = "tunnel.start"
	problemTunnelConnection = "tunnel.connection"
	problemTunnelPorts      = "tunnel.ports"

	// tunnelEventInterval is how often tunnel.state is sent unchanged;
	// tunnelFastInterval how often the connector is asked for tunnelFastFor
	// after a change, so the page turns Live quickly.
	tunnelEventInterval = time.Minute
	tunnelFastInterval  = 5 * time.Second
	tunnelFastFor       = 2 * time.Minute
	// tunnelUnsureInterval is how often the container's state is looked up
	// (in memory) while ports wait for it (tunnelFile.Unsure).
	tunnelUnsureInterval = time.Second
	// tunnelRereadApps is how often the apps are read again, unchanged,
	// while one of them can't be read.
	tunnelRereadApps = 10 * time.Minute

	tunnelSetBound      = 5 * time.Minute
	tunnelRetryFirst    = 30 * time.Second
	tunnelRetryMax      = 10 * time.Minute
	tunnelNoConnection  = 2 * time.Minute
	tunnelProbeWait     = 3 * time.Second
	tunnelProbeMaxBytes = 1 << 20
	maxTunnelToken      = 8 << 10

	// nobodyID is the cloudflared image's own user, used when the agent is
	// root.
	nobodyID = 65532
)

// tunnelNoConnectionText is tunnel.connection's message.
const tunnelNoConnectionText = "The Cloudflare Tunnel connector runs, but has had no connection to Cloudflare for two minutes. " +
	"Allow outgoing connections to port 7844 (TCP and UDP)."

// tunnelPortsText is tunnel.ports' message, there while AllPorts is held.
const tunnelPortsText = "Winterflow lost its record of this server's Cloudflare Tunnel, so apps can't be given new ports until it has checked which ones Cloudflare still uses. " +
	"Check the Cloudflare connection in Settings."

// TunnelDocker is the orchestrator as the tunnel service uses it.
type TunnelDocker interface {
	TunnelApps() (apps []command.TunnelApp, complete bool)
	AppName(appID string) string
	AppGone(appID string) bool
	SetHeldPorts(ports map[int]string)
	ConnectorState() (tunnelID, state string, ok bool)
	StartConnector(ctx context.Context, s dockercompose.ConnectorSpec) error
	ResumeConnector(ctx context.Context) error
	RemoveConnector(ctx context.Context, tunnelID string) error
}

// TunnelDeps wires a TunnelService. Dir is its folder ({data}/tunnel);
// Decrypt opens a ciphertext for this server's key (crypto.ErrPrivateKey when
// the key can't be read). Now and HTTP may be nil.
type TunnelDeps struct {
	Dir     string
	Docker  TunnelDocker
	Decrypt func(ciphertext string) (string, error)
	Board   *agentsettings.Board
	Log     *logger.Logger
	Now     func() time.Time
	HTTP    *http.Client
}

// tunnelPort is a host port Cloudflare may route a tunnel hostname to. It is
// written down before the report that names it and may be given to another
// app only once release says so. Apps are the apps that published on it (none
// when only the connector's configuration named it); Epoch and Seq name the
// first of the latest unbroken run of reports in which all of them
// were read and none publishes on it (0: there is none). Port
// dockercompose.AllPorts stands for every port: the state was lost, and Epoch
// and Seq name the first report since. Named: only the connector's
// configuration named the port when AllPorts ended, so an app that can't be
// read may be behind it, which no acknowledgement is about.
type tunnelPort struct {
	Port  int      `json:"port"`
	Apps  []string `json:"apps"`
	Name  string   `json:"name"`
	Named bool     `json:"named,omitempty"`
	Epoch int64    `json:"epoch"`
	Seq   int64    `json:"seq"`
}

func (p tunnelPort) freedAt() command.TunnelAck {
	return command.TunnelAck{Epoch: p.Epoch, Seq: p.Seq}
}

// tunnelFile is tunnel.json. Image is the pin the running container was
// made from, empty until a start went through. Unsure: there was no state at
// all, and it is not known yet whether a connector of ours exists, which
// tells a lost state from a first start; every port is held until then.
// Deleting are the apps with a port here whose folder was about to go.
type tunnelFile struct {
	Epoch       int64        `json:"epoch"`
	Unsure      bool         `json:"unsure,omitempty"`
	Deleting    []string     `json:"deleting,omitempty"`
	TunnelID    string       `json:"tunnel_id,omitempty"`
	Token       string       `json:"token,omitempty"`
	Image       string       `json:"image,omitempty"`
	MetricsPort int          `json:"metrics_port,omitempty"`
	Ports       []tunnelPort `json:"ports"`
}

// TunnelService runs the server's Cloudflare tunnel connector (tunnel.set)
// and reports what the apps publish through it (tunnel.state). It holds
// every port it ever reported until nothing at Cloudflare or in the
// connector can lead to it.
//
// ops is held by whoever changes the container, for minutes when an image is
// pulled; the report loop only ever tries it. mu guards the rest, for memory
// and file work alone; the orchestrator's port lock and the board's are taken
// under it, never the other way round. An app's file lock comes before it
// (Deleting), so no app is read with mu held.
type TunnelService struct {
	d   TunnelDeps
	now func() time.Time
	ops chan struct{}
	// wakeup makes Run report again.
	wakeup chan struct{}
	// announced: that report is sent even when nothing changed.
	announced atomic.Bool

	// Replaced in tests.
	freePort  func() (int, error)
	probeWait time.Duration

	mu    sync.Mutex
	file  tunnelFile
	saved []byte // tunnel.json as last written
	seq   int64  // the last report's
	ack   command.TunnelAck
	// appsChanged asks for the apps to be read again; opGen counts the
	// starts and ends of container changes, acting is true between them.
	appsChanged bool
	opGen       int
	acting      bool

	// attempts counts the starts since the connector last answered; nextTry
	// is when the next one may be made.
	attempts int
	nextTry  time.Time
	// The problems now: a start that failed, a state that can't be saved,
	// and the moment the running connector was first seen without a
	// connection.
	startErr, saveErr string
	noConnSince       time.Time
	fastUntil         time.Time

	// Only the report loop uses these: the apps as last read, the names of
	// those that publish, those that are gone for good, whether all were
	// read and when; the last event (nil: none), and whether a minute's
	// report is still owed; the container's last known state and tunnel; the
	// connector's last known answers, with the opGen they were read at.
	apps      []command.TunnelApp
	names     map[string]string
	gone      []string
	allRead   bool
	readAt    time.Time
	last      *command.TunnelState
	owed      bool
	container string
	label     string
	seen      connectorProbe
	seenGen   int
}

// NewTunnelService reads the stored state and holds its ports, so it is made
// before anything can give one out.
func NewTunnelService(d TunnelDeps) *TunnelService {
	if abs, err := filepath.Abs(d.Dir); err == nil {
		d.Dir = abs // docker -v takes no relative path
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.HTTP == nil {
		d.HTTP = &http.Client{
			Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	s := &TunnelService{d: d, now: d.Now, ops: make(chan struct{}, 1), wakeup: make(chan struct{}, 1),
		freePort: freeLoopbackPort, probeWait: tunnelProbeWait, appsChanged: true, container: command.TunnelContainerNone}
	s.file = s.load()
	s.file.Epoch = max(s.file.Epoch+1, d.Now().UnixMilli())
	if s.file.TunnelID != "" {
		s.container = command.TunnelContainerStarting
	}
	s.holdLocked()
	s.problemsLocked()
	return s
}

// WireTunnel makes the agent's tunnel service and gives it to its
// dispatcher; nil where the platform has no connector.
func WireTunnel(cfg *config.ServerConfig, orch *dockercompose.Repository, d *Dispatcher, board *agentsettings.Board, log *logger.Logger) *TunnelService {
	if !TunnelSupported(runtime.GOARCH) {
		return nil
	}
	s := NewTunnelService(TunnelDeps{
		Dir: filepath.Join(cfg.GetAgentDataDir(), "tunnel"), Docker: orch, Board: board, Log: log,
		Decrypt: func(ciphertext string) (string, error) {
			return crypto.DecryptWithPrivateKey(cfg.GetAgentKeyPath(), ciphertext)
		},
	})
	d.SetTunnel(s)
	orch.OnAppDelete(s.Deleting)
	orch.OnAppCommit(s.Changed)
	return s
}

// load reads tunnel.json. When it was lost or can't be read, which ports it
// held is not known: all are.
func (s *TunnelService) load() (f tunnelFile) {
	raw, err := os.ReadFile(s.path(tunnelFileName))
	if errors.Is(err, fs.ErrNotExist) {
		// A token without it means it was lost.
		if _, terr := os.Lstat(s.path(tunnelTokenName)); errors.Is(terr, fs.ErrNotExist) {
			return tunnelFile{Unsure: true}
		}
	}
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err == nil && f.Epoch <= 0 {
		err = errors.New("it has no epoch")
	}
	if err != nil {
		s.d.Log.Error("tunnel state can't be read; every port is held until Cloudflare's configuration is confirmed", "error", err)
		f = tunnelFile{}
		f.holdAll()
		return f
	}
	if f.TunnelID != "" || f.Token != "" {
		if _, err := s.openToken(f.Token); errors.Is(err, errTunnelToken) || !dockercompose.ValidTunnelID(f.TunnelID) {
			s.d.Log.Error("the stored tunnel can't be used on this server any more; waiting for its token", "tunnel_id", f.TunnelID)
			f.dropTunnel()
		}
	}
	return f
}

// dropTunnel forgets a tunnel whose token can't be used, so the reports ask
// for another. What a lost state holds waits for an acknowledgement of a
// later report: the tunnel is still there, and so are its routes.
func (f *tunnelFile) dropTunnel() {
	f.TunnelID, f.Token, f.Image, f.MetricsPort = "", "", "", 0
	for i := range f.Ports {
		if p := &f.Ports[i]; p.Named || p.Port == dockercompose.AllPorts {
			p.Epoch, p.Seq = 0, 0
		}
	}
}

// holdAll holds every port: the state was lost.
func (f *tunnelFile) holdAll() {
	f.Unsure = false
	if !slices.ContainsFunc(f.Ports, func(p tunnelPort) bool { return p.Port == dockercompose.AllPorts }) {
		f.Ports = append(f.Ports, tunnelPort{Port: dockercompose.AllPorts})
	}
}

func (s *TunnelService) path(name string) string { return filepath.Join(s.d.Dir, name) }

// Changed says that an app's configuration may have changed: the apps are
// read again and reported now. It never waits. A nil service ignores it.
func (s *TunnelService) Changed() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.appsChanged = true
	s.mu.Unlock()
	wake(s.wakeup)
}

// Deleting says that an app's folder is about to be removed, with the app's
// file lock held. It is written down when a port waits for the app, so an
// agent stop before Forget doesn't hold that port for good; a failed write
// (a full disk) doesn't stop the delete.
func (s *TunnelService) Deleting(appID string) {
	s.mu.Lock()
	published := slices.ContainsFunc(s.file.Ports, func(p tunnelPort) bool { return slices.Contains(p.Apps, appID) })
	if published && !slices.Contains(s.file.Deleting, appID) {
		s.file.Deleting = append(s.file.Deleting, appID)
		_ = s.saveLocked()
	}
	s.appsChanged = true // a list read before this may still have it
	s.mu.Unlock()
	wake(s.wakeup)
}

// Forget says that an app was deleted. Only this, or Deleting and a folder
// that is gone, makes a missing app count as gone: one that merely can't be
// found may come back with its hostnames.
func (s *TunnelService) Forget(appID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.forgetLocked(appID)
	_ = s.saveLocked()
	s.appsChanged = true // a list read before this may still have it
	s.mu.Unlock()
	wake(s.wakeup)
}

func (s *TunnelService) forgetLocked(appID string) {
	is := func(a string) bool { return a == appID }
	for i := range s.file.Ports {
		s.file.Ports[i].Apps = slices.DeleteFunc(s.file.Ports[i].Apps, is)
	}
	s.file.Deleting = slices.DeleteFunc(s.file.Deleting, is)
}

// --- tunnel.set ---------------------------------------------------------------

// errTunnelToken is all that is said about a token that can't be used. With
// errTunnelKey nothing is known about it: it is kept, and tried again.
var (
	errTunnelToken = errors.New("the tunnel token could not be decrypted on this server")
	errTunnelKey   = errors.New("the server's key can't be read, so its tunnel token can't be decrypted now")
)

// tunnelTokenRe is the shape of a tunnel token (base64).
var tunnelTokenRe = regexp.MustCompile(`^[A-Za-z0-9+/=_-]+$`)

// Set serves tunnel.set: it notes the acknowledged report, removes the
// connector of in.Remove, then runs in.TunnelID. It may take minutes (it
// pulls the image).
func (s *TunnelService) Set(ctx context.Context, in command.TunnelSetRequest) error {
	if (in.TunnelID == "") != (in.Token == "") {
		return errors.New("tunnel_id and token are given together")
	}
	for _, id := range []string{in.TunnelID, in.Remove} {
		if id != "" && !dockercompose.ValidTunnelID(id) {
			return errors.New("invalid tunnel id")
		}
	}
	if in.TunnelID == "" {
		s.noteAck(in.Ack)
	} // else once the tunnel is stored: see runTunnel
	if in.TunnelID == "" && in.Remove == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, tunnelSetBound)
	defer cancel()
	select {
	case s.ops <- struct{}{}:
	case <-ctx.Done():
		return errors.New("the tunnel connector is busy")
	}
	s.beginOp()
	defer func() {
		s.mu.Lock()
		s.fastUntil = s.now().Add(tunnelFastFor)
		s.mu.Unlock()
		s.endOp()
	}()
	if in.Remove != "" {
		if err := s.remove(ctx, in.Remove); err != nil {
			return err
		}
	}
	if in.TunnelID != "" {
		return s.runTunnel(ctx, in.TunnelID, in.Token, in.Ack)
	}
	return nil
}

// noteAck keeps the newest acknowledged report. One this agent never made
// says nothing: after a lost state file and a clock set back, an old
// acknowledgement would otherwise be newer than every report.
func (s *TunnelService) noteAck(a command.TunnelAck) {
	s.mu.Lock()
	s.noteAckLocked(a)
	s.mu.Unlock()
	wake(s.wakeup)
}

func (s *TunnelService) noteAckLocked(a command.TunnelAck) {
	made := a.Epoch < s.file.Epoch || a.Epoch == s.file.Epoch && a.Seq <= s.seq
	if made && s.ack.Before(a) {
		s.ack = a
	}
}

// beginOp and endOp bracket a change of the container, with ops held; endOp
// lets it go.
func (s *TunnelService) beginOp() {
	s.mu.Lock()
	s.beginOpLocked()
	s.mu.Unlock()
	wake(s.wakeup)
}

func (s *TunnelService) beginOpLocked() { s.acting = true; s.opGen++ }

func (s *TunnelService) endOp() {
	s.mu.Lock()
	s.acting = false
	s.opGen++
	s.noConnSince = time.Time{}
	s.mu.Unlock()
	<-s.ops
	wake(s.wakeup)
}

// remove stops the connector of tunnel id and deletes its token, when it is
// its. tunnel.json stays, without the tunnel: the epoch and the held ports
// outlive it.
func (s *TunnelService) remove(ctx context.Context, id string) error {
	s.mu.Lock()
	if s.file.TunnelID == id {
		s.file.TunnelID, s.file.Token, s.file.Image, s.file.MetricsPort = "", "", "", 0
		s.startErr, s.attempts, s.nextTry, s.noConnSince = "", 0, time.Time{}, time.Time{}
		s.problemsLocked()
	}
	none := s.file.TunnelID == ""
	err := s.saveLocked()
	s.mu.Unlock()
	if none {
		if terr := s.removeToken(); err == nil {
			err = terr
		}
	}
	if derr := s.d.Docker.RemoveConnector(ctx, id); derr != nil && !errors.Is(derr, dockercompose.ErrForeignContainer) {
		return errors.New(command.ExternalSentence("The Cloudflare Tunnel connector could not be removed", derr.Error()))
	}
	if err != nil {
		return fmt.Errorf("the tunnel's files could not be removed: %w", err)
	}
	return nil
}

// removeToken deletes the token and what an interrupted write left of it.
func (s *TunnelService) removeToken() error {
	left, _ := filepath.Glob(s.path("." + tunnelTokenName + "-*"))
	for _, path := range left {
		_ = os.Remove(path)
	}
	if err := os.Remove(s.path(tunnelTokenName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// runTunnel makes tunnel id with its encrypted token the server's, now,
// whatever wait an earlier failure left. The acknowledgement counts from the
// moment the tunnel is stored: with neither a tunnel nor a connector it would
// end the hold on every port, though the connector still to come has routes.
func (s *TunnelService) runTunnel(ctx context.Context, id, ciphertext string, ack command.TunnelAck) error {
	token, err := s.openToken(ciphertext)
	if err != nil {
		return err
	}
	label, state, ok := s.d.Docker.ConnectorState()
	onDisk, _ := os.ReadFile(s.path(tunnelTokenName))
	s.mu.Lock()
	same := ok && state == "running" && label == id && s.file.TunnelID == id && s.file.Image == dockercompose.ConnectorImage &&
		string(onDisk) == token && s.startErr == "" && !s.noConnectionLocked()
	s.file.TunnelID, s.file.Token = id, ciphertext
	s.noteAckLocked(ack)
	if s.file.Unsure {
		s.file.holdAll() // the container that could tell is replaced now
	}
	s.mu.Unlock()
	if same {
		return s.save()
	}
	s.mu.Lock()
	s.attempts, s.nextTry = 1, s.now().Add(tunnelRetryFirst)
	s.mu.Unlock()
	err = s.start(ctx)
	s.mu.Lock()
	s.nextTry = s.now().Add(tunnelRetryFirst) // the start may have taken minutes
	s.mu.Unlock()
	return err
}

// openToken decrypts and checks a token; its error never quotes one.
func (s *TunnelService) openToken(ciphertext string) (string, error) {
	token, err := s.d.Decrypt(ciphertext)
	if errors.Is(err, crypto.ErrPrivateKey) {
		return "", errTunnelKey
	}
	if err != nil || len(token) > maxTunnelToken || !tunnelTokenRe.MatchString(token) {
		return "", errTunnelToken
	}
	return token, nil
}

// writeToken replaces the token file and answers the user cloudflared runs
// as, which owns it: the agent's own, or the image's when that is root.
func (s *TunnelService) writeToken() (uid, gid int, err error) {
	s.mu.Lock()
	ciphertext := s.file.Token
	s.mu.Unlock()
	token, err := s.openToken(ciphertext)
	if err != nil {
		return 0, 0, err
	}
	path := s.path(tunnelTokenName)
	// Docker makes a folder of a bind source that is missing.
	if info, err := os.Lstat(path); err == nil && info.IsDir() {
		if err := os.Remove(path); err != nil {
			return 0, 0, err
		}
	}
	if err := writeTunnelFile(path, []byte(token)); err != nil {
		return 0, 0, err
	}
	uid, gid = os.Getuid(), os.Getgid()
	if uid == 0 {
		uid, gid = nobodyID, nobodyID
		if err := os.Chown(path, uid, gid); err != nil {
			return 0, 0, err
		}
	}
	return uid, gid, nil
}

// start makes the container of the stored tunnel anew, on a new metrics
// port. ops is held.
func (s *TunnelService) start(ctx context.Context) error {
	return s.outcome(ctx, func() error {
		uid, gid, err := s.writeToken()
		if err != nil {
			return err
		}
		port, err := s.freePort()
		if err != nil {
			return err
		}
		// Written first, so a container this agent does not live to hear of
		// is known by its port, and replaced: it has no image yet.
		s.mu.Lock()
		id, oldPort := s.file.TunnelID, s.file.MetricsPort
		s.file.MetricsPort, s.file.Image = port, ""
		err = s.saveLocked()
		s.mu.Unlock()
		if err != nil {
			return err
		}
		err = s.d.Docker.StartConnector(ctx, dockercompose.ConnectorSpec{
			TunnelID: id, TokenFile: s.path(tunnelTokenName), UID: uid, GID: gid, MetricsPort: port,
		})
		s.mu.Lock()
		if err != nil {
			s.file.MetricsPort = oldPort // the previous container may still run
		} else {
			s.file.Image = dockercompose.ConnectorImage
		}
		serr := s.saveLocked()
		s.mu.Unlock()
		if err == nil {
			err = serr
		}
		return err
	})
}

// resume starts the stopped container again. ops is held.
func (s *TunnelService) resume(ctx context.Context) error {
	return s.outcome(ctx, func() error {
		if _, _, err := s.writeToken(); err != nil {
			return err
		}
		return s.d.Docker.ResumeConnector(ctx)
	})
}

// outcome runs a start and keeps its failure as the problem tunnel.start.
// It stays there until the connector answers. A stored token that can't be
// decrypted any more is dropped instead: the reports ask for another.
func (s *TunnelService) outcome(ctx context.Context, fn func() error) error {
	err := fn()
	if err == nil {
		return nil
	}
	if errors.Is(err, errTunnelToken) {
		s.d.Log.Error("the stored tunnel token can't be decrypted on this server any more; waiting for another")
		s.mu.Lock()
		defer s.mu.Unlock()
		s.file.dropTunnel()
		s.startErr, s.attempts, s.nextTry = "", 0, time.Time{}
		_ = s.saveLocked()
		s.problemsLocked()
		return err
	}
	var text string
	switch {
	case errors.Is(err, dockercompose.ErrForeignContainer):
		text = "A container named winterflow-cloudflared exists that Winterflow did not create. Remove or rename it."
	case errors.Is(err, dockercompose.ErrRootlessDocker):
		text = "Cloudflare Tunnel does not work with rootless Docker."
	default:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("it took longer than %d minutes: %w", int(tunnelSetBound.Minutes()), err)
		}
		text = command.ExternalSentence("The Cloudflare Tunnel connector could not be started", err.Error())
	}
	s.mu.Lock()
	s.startErr = text
	s.problemsLocked()
	s.mu.Unlock()
	return errors.New(text)
}

// --- state on disk --------------------------------------------------------------

func (s *TunnelService) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

// saveLocked writes tunnel.json when it changed.
func (s *TunnelService) saveLocked() error {
	raw, _ := json.Marshal(s.file) // plain strings and numbers
	if bytes.Equal(raw, s.saved) {
		return nil
	}
	err := writeTunnelFile(s.path(tunnelFileName), raw)
	if err != nil {
		s.saveErr = command.ExternalSentence("The tunnel's state can't be saved, so changes of the apps' tunnel hostnames are not published", err.Error())
	} else {
		s.saved, s.saveErr = raw, ""
	}
	s.problemsLocked()
	return err
}

// writeTunnelFile replaces a file. Its error names that file, not the
// temporary one, which has another name each time: a problem's text has to
// stay the same while nothing changed.
func writeTunnelFile(path string, data []byte) error {
	err := fsutil.WriteFileAtomic(path, data, 0o600, "."+filepath.Base(path)+"-*")
	if err == nil {
		return nil
	}
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(err) {
		err = cause
	}
	return &os.PathError{Op: "write", Path: path, Err: err}
}

// holdLocked hands the held ports to the port allocation.
func (s *TunnelService) holdLocked() {
	held := make(map[int]string, len(s.file.Ports)+1)
	if s.file.Unsure {
		held[dockercompose.AwaitDocker] = ""
	}
	for _, p := range s.file.Ports {
		held[p.Port] = p.Name
	}
	s.d.Docker.SetHeldPorts(held)
}

// --- held ports -------------------------------------------------------------------

// trackLocked brings the ports in step with the apps as report will tell
// them; gone are the marked ones whose folder went. Any other app that is not
// in apps was not read: a port it published on is neither in use nor free.
func (s *TunnelService) trackLocked(apps []command.TunnelApp, gone []string, report command.TunnelAck, names map[string]string) {
	for _, a := range gone {
		s.forgetLocked(a)
	}
	read := map[string]bool{}
	users := map[int][]string{}
	for _, a := range apps {
		read[a.AppID] = true
		for _, rt := range a.Routes {
			if !slices.Contains(users[rt.Port], a.AppID) {
				users[rt.Port] = append(users[rt.Port], a.AppID)
			}
		}
	}
	for port, by := range users {
		i := slices.IndexFunc(s.file.Ports, func(p tunnelPort) bool { return p.Port == port })
		if i < 0 {
			s.file.Ports = append(s.file.Ports, tunnelPort{Port: port, Name: names[by[0]]})
			i = len(s.file.Ports) - 1
		}
		p := &s.file.Ports[i]
		if p.Name == "" { // only the connector's configuration named it so far
			p.Name = names[by[0]]
		}
		for _, a := range by {
			if !slices.Contains(p.Apps, a) {
				p.Apps = append(p.Apps, a)
			}
		}
		p.Named = false
	}
	// A marked app that was read is there after all.
	s.file.Deleting = slices.DeleteFunc(s.file.Deleting, func(a string) bool { return read[a] })
	slices.SortFunc(s.file.Ports, func(a, b tunnelPort) int { return a.Port - b.Port })
	for i := range s.file.Ports {
		p := &s.file.Ports[i]
		free := len(users[p.Port]) == 0 && !slices.ContainsFunc(p.Apps, func(a string) bool { return !read[a] })
		switch {
		case !free:
			p.Epoch, p.Seq = 0, 0
		case p.Epoch == 0:
			p.Epoch, p.Seq = report.Epoch, report.Seq
		}
	}
}

// releaseLocked lets go of the ports nothing can lead to any more: no app
// publishes on it (all of its apps were read), the API acknowledged a report
// that said so, and the configuration the connector applied doesn't name it,
// or there is no connector (gone). An applied of nil is not known.
//
// AllPorts ends after an acknowledgement too: without a stored tunnel once
// there is no connector, else once the stored tunnel's applied configuration
// was read. The ports it names are held from then on, since an app that can't
// be read may be behind them (Named); report, which is about to be sent, has
// none of them. While a tunnel is stored, a missing container ends neither:
// the next one applies the same configuration.
func (s *TunnelService) releaseLocked(ack command.TunnelAck, gone bool, applied *appliedConfig, report command.TunnelAck) {
	var named []int
	s.file.Ports = slices.DeleteFunc(s.file.Ports, func(p tunnelPort) bool {
		if p.Epoch == 0 || ack.Before(p.freedAt()) {
			return false
		}
		all := p.Port == dockercompose.AllPorts
		switch {
		case gone && (!all && !p.Named || s.file.TunnelID == ""):
			return true
		case applied == nil || applied.anyPort:
			return false
		case all:
			named = applied.ports
			return true
		}
		return !slices.Contains(applied.ports, p.Port)
	})
	for _, port := range named {
		if !slices.ContainsFunc(s.file.Ports, func(p tunnelPort) bool { return p.Port == port }) {
			s.file.Ports = append(s.file.Ports, tunnelPort{Port: port, Named: true, Epoch: report.Epoch, Seq: report.Seq})
		}
	}
	slices.SortFunc(s.file.Ports, func(a, b tunnelPort) int { return a.Port - b.Port })
}

// --- the connector's metrics address ------------------------------------------------

// appliedConfig is the tunnel configuration the connector runs: its
// hostnames and the ports its rules lead to. anyPort is true when a rule's
// port can't be told.
type appliedConfig struct {
	hostnames []string
	ports     []int
	anyPort   bool
}

// connectorProbe is one look at the connector: whether /ready answered, its
// connections, and the applied configuration (nil: not known, or none yet).
type connectorProbe struct {
	ready       bool
	connections int
	applied     *appliedConfig
}

func (s *TunnelService) probe(ctx context.Context, port int) connectorProbe {
	ctx, cancel := context.WithTimeout(ctx, s.probeWait)
	defer cancel()
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	var out connectorProbe
	var wg sync.WaitGroup
	wg.Go(func() {
		// 503 without a connection, with the same body.
		if raw, ok := s.fetch(ctx, base+"/ready", http.StatusOK, http.StatusServiceUnavailable); ok {
			out.connections, out.ready = parseReady(raw)
		}
	})
	wg.Go(func() {
		if raw, ok := s.fetch(ctx, base+"/config", http.StatusOK); ok {
			out.applied = parseApplied(raw)
		}
	})
	wg.Wait()
	return out
}

// fetch GETs a small body from the connector's loopback address. Whatever
// else may listen there is not trusted: the size and the time are bounded.
func (s *TunnelService) fetch(ctx context.Context, addr string, statuses ...int) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, false
	}
	resp, err := s.d.HTTP.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if !slices.Contains(statuses, resp.StatusCode) {
		return nil, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, tunnelProbeMaxBytes+1))
	return raw, err == nil && len(raw) <= tunnelProbeMaxBytes
}

func parseReady(raw []byte) (connections int, ok bool) {
	var body struct {
		ReadyConnections *int `json:"readyConnections"`
	}
	if json.Unmarshal(raw, &body) != nil || body.ReadyConnections == nil || *body.ReadyConnections < 0 {
		return 0, false
	}
	return *body.ReadyConnections, true
}

// parseApplied reads /config; nil when it is not one, or when no
// configuration arrived yet (version 0 or -1 with nothing but a catch-all).
func parseApplied(raw []byte) *appliedConfig {
	var body struct {
		Version *int `json:"version"`
		Config  struct {
			Ingress []struct {
				Hostname string `json:"hostname"`
				Service  string `json:"service"`
			} `json:"ingress"`
		} `json:"config"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Version == nil || len(body.Config.Ingress) == 0 {
		return nil
	}
	out := &appliedConfig{}
	for _, rule := range body.Config.Ingress {
		if h := strings.ToLower(rule.Hostname); h != "" && len(h) <= 253 && !slices.Contains(out.hostnames, h) {
			out.hostnames = append(out.hostnames, h)
		}
		if strings.HasPrefix(rule.Service, "http_status:") {
			continue
		}
		if port, ok := servicePort(rule.Service); ok {
			out.ports = append(out.ports, port)
		} else {
			out.anyPort = true
		}
	}
	if *body.Version <= 0 && len(out.hostnames) == 0 {
		return nil
	}
	return out
}

// servicePort is the port of a rule's service URL.
func servicePort(service string) (int, bool) {
	u, err := url.Parse(service)
	if err != nil || u.Hostname() == "" {
		return 0, false
	}
	if u.Port() == "" {
		switch u.Scheme {
		case "http":
			return 80, true
		case "https":
			return 443, true
		}
		return 0, false
	}
	port, err := strconv.Atoi(u.Port())
	return port, err == nil
}

// freeLoopbackPort picks a port nothing listens on.
func freeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// --- the report loop ------------------------------------------------------------------

// Announce has Run send tunnel.state at once, changed or not. It doesn't wait.
func (s *TunnelService) Announce() {
	s.announced.Store(true)
	wake(s.wakeup)
}

// Run sends tunnel.state at start, every minute, on every change and when
// Announce asks for it until ctx is done, and keeps the stored tunnel's
// connector running. A send that fails is made up for by the minute's report.
func (s *TunnelService) Run(ctx context.Context, sink EventSink) {
	var lastFull time.Time
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wakeup:
		}
		full := s.announced.Swap(false) || lastFull.IsZero() || time.Since(lastFull) >= tunnelEventInterval
		if full {
			lastFull = time.Now()
		}
		if fix := s.pass(ctx, sink, full); fix != nil {
			go fix()
		}
		timer.Reset(s.nextLook(time.Until(lastFull.Add(tunnelEventInterval))))
	}
}

// nextLook is how long the loop may sleep: until the next minute's report,
// or less while a change settles or a start is due.
func (s *TunnelService) nextLook(minute time.Duration) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, d := s.now(), minute
	if s.file.Unsure {
		d = min(d, tunnelUnsureInterval)
	}
	if s.file.TunnelID != "" {
		if now.Before(s.fastUntil) {
			d = min(d, tunnelFastInterval)
		}
		if now.Before(s.nextTry) {
			d = min(d, s.nextTry.Sub(now))
		}
	}
	return max(d, 0)
}

// pass looks at the connector and the apps once, updates the held ports,
// and sends the state when it changed, or when always is set. It answers the
// container work that is due, which the caller runs off this goroutine.
func (s *TunnelService) pass(ctx context.Context, sink EventSink, always bool) (fix func()) {
	always = always || s.owed
	s.owed = always
	s.mu.Lock()
	gen, ack, port := s.opGen, s.ack, s.file.MetricsPort
	id := s.file.TunnelID
	s.mu.Unlock()

	// The connector is read after the acknowledgement: what it runs then is
	// at least as new as what was acknowledged.
	label, state, known := s.d.Docker.ConnectorState()
	mine := known && state == "running" && id != "" && label == id
	var seen connectorProbe
	if mine && port != 0 {
		seen = s.probe(ctx, port)
	}

	s.readApps(always)

	s.mu.Lock()
	if s.appsChanged {
		// Changed again since: what was read may be the state before it.
		s.mu.Unlock()
		wake(s.wakeup)
		return nil
	}
	settled := gen == s.opGen && !s.acting // what was seen is still true
	report := command.TunnelAck{Epoch: s.file.Epoch, Seq: s.seq + 1}
	if known && settled {
		s.label, s.seen, s.seenGen = label, seen, gen
	}
	if settled && known && s.file.Unsure {
		if label != "" {
			s.file.holdAll()
		}
		s.file.Unsure = false
	}
	s.trackLocked(s.apps, s.gone, report, s.names)
	if settled {
		s.releaseLocked(ack, known && state == "", seen.applied, report)
		s.observeLocked(known, mine, seen)
	}
	if !known && s.seenGen == s.opGen {
		seen = s.seen // a docker ps that failed says nothing; good for the report only
	}
	err := s.saveLocked()
	// Even when that failed: a port let go of here is held again after a
	// restart, and one that is new is held already.
	s.holdLocked()
	if err != nil {
		// Nothing is reported that is not on disk. Tried again within the minute.
		s.mu.Unlock()
		return nil
	}
	st := s.stateLocked(report, state, known, settled, seen)
	if settled {
		fix = s.dueLocked(ctx, label, state, known)
		if fix != nil {
			st.Container = command.TunnelContainerStarting
		}
	}
	if !always && s.last != nil && sameTunnelState(*s.last, st) {
		s.mu.Unlock()
		return fix
	}
	if s.last == nil || !reflect.DeepEqual(s.last.Apps, st.Apps) || !slices.Equal(s.last.Held, st.Held) {
		s.fastUntil = s.now().Add(tunnelFastFor)
	}
	s.seq = report.Seq
	s.mu.Unlock()

	s.last, s.owed = &st, false
	payload, err := json.Marshal(st)
	if err != nil {
		return fix
	}
	if err := sink(bus.EventTunnelState, payload); err != nil {
		s.d.Log.Debug("tunnel state event not sent", "error", err)
	}
	return fix
}

// readApps reads the apps again when one may have changed, and now and then
// while some could not be read.
func (s *TunnelService) readApps(always bool) {
	s.mu.Lock()
	need := s.appsChanged || always && !s.allRead && s.now().Sub(s.readAt) >= tunnelRereadApps
	s.appsChanged = false
	deleting := slices.Clone(s.file.Deleting)
	s.mu.Unlock()
	if need {
		s.readAt = s.now()
		s.apps, s.allRead = s.d.Docker.TunnelApps()
		if s.apps == nil {
			s.apps = []command.TunnelApp{}
		}
		s.names = map[string]string{}
		for _, a := range s.apps {
			if len(a.Routes) > 0 {
				s.names[a.AppID] = s.d.Docker.AppName(a.AppID)
			}
		}
		s.gone = slices.DeleteFunc(deleting, func(a string) bool { return !s.d.Docker.AppGone(a) })
	}
}

func sameTunnelState(a, b command.TunnelState) bool {
	a.Epoch, a.Seq = b.Epoch, b.Seq
	return reflect.DeepEqual(a, b)
}

// observeLocked keeps the problems in step with what the connector answers.
func (s *TunnelService) observeLocked(known, mine bool, seen connectorProbe) {
	switch {
	case !known:
		return
	case !mine || seen.connections > 0:
		s.noConnSince = time.Time{}
	case s.noConnSince.IsZero():
		s.noConnSince = s.now()
	}
	if seen.ready && s.file.Image == dockercompose.ConnectorImage {
		s.startErr, s.attempts, s.nextTry = "", 0, time.Time{}
	}
	s.problemsLocked()
}

func (s *TunnelService) noConnectionLocked() bool {
	return !s.noConnSince.IsZero() && s.now().Sub(s.noConnSince) >= tunnelNoConnection
}

// problemsLocked puts the problems on the board, or takes them off.
func (s *TunnelService) problemsLocked() {
	set := func(id, msg string) {
		if msg == "" {
			s.d.Board.Clear(tunnelProblemSource, id)
			return
		}
		s.d.Board.Set(tunnelProblemSource, command.Problem{ID: id, Section: "tunnel", Severity: command.SeverityError, Message: msg})
	}
	start, connection := s.errorsLocked()
	set(problemTunnelStart, start)
	set(problemTunnelConnection, connection)
	ports := ""
	if slices.ContainsFunc(s.file.Ports, func(p tunnelPort) bool { return p.Port == dockercompose.AllPorts }) {
		ports = tunnelPortsText
	}
	set(problemTunnelPorts, ports)
}

func (s *TunnelService) errorsLocked() (start, connection string) {
	if start = s.startErr; start == "" {
		start = s.saveErr
	}
	if s.noConnectionLocked() {
		connection = tunnelNoConnectionText
	}
	return start, connection
}

// stateLocked is the event. Without a stored tunnel it names the one a
// container of ours has, as unmanaged: the API sends its token or has it
// removed.
func (s *TunnelService) stateLocked(report command.TunnelAck, state string, known, settled bool, seen connectorProbe) command.TunnelState {
	st := command.TunnelState{Epoch: report.Epoch, Seq: report.Seq, Apps: s.apps, Held: []int{}, Serving: []string{},
		TunnelID: s.file.TunnelID, Connections: seen.connections}
	for _, p := range s.file.Ports {
		if p.Epoch != 0 {
			st.Held = append(st.Held, p.Port)
		}
	}
	if st.TunnelID == "" {
		st.TunnelID = s.label
	}
	if seen.applied != nil && settled {
		st.Serving = append(st.Serving, seen.applied.hostnames...)
	}
	switch {
	case s.acting:
		s.container = command.TunnelContainerStarting
	case st.TunnelID == "":
		s.container = command.TunnelContainerNone
	case s.file.TunnelID == "" && (!settled || s.seenGen != s.opGen):
		// The container changed since it was last seen: it may be gone.
		s.container = command.TunnelContainerStarting
	case s.file.TunnelID == "":
		s.container = command.TunnelContainerUnmanaged
	case known && state == "running" && s.label == st.TunnelID:
		s.container = command.TunnelContainerRunning
	case s.startErr != "":
		s.container = command.TunnelContainerFailed
	case !known && s.container == command.TunnelContainerRunning: // as before
	default:
		s.container = command.TunnelContainerStarting
	}
	st.Container = s.container
	if st.Error, _ = s.errorsLocked(); st.Error == "" {
		_, st.Error = s.errorsLocked()
	}
	return st
}

// dueLocked decides what the connector's container needs now: a missing one
// (or one of another tunnel or image) is made, a stopped one started, and one
// that would not start or stay up is made anew after a growing wait. The
// answer runs with ops held.
func (s *TunnelService) dueLocked(ctx context.Context, label, state string, known bool) func() {
	if s.file.TunnelID == "" || !known {
		return nil
	}
	ours := label == s.file.TunnelID && s.file.Image == dockercompose.ConnectorImage
	now := s.now()
	if ours && state == "running" || state == "removing" || now.Before(s.nextTry) {
		return nil
	}
	if ours && state == "restarting" && s.attempts == 0 {
		// Docker starts it again by itself, after a reboot for one.
		s.attempts, s.nextTry = 1, now.Add(tunnelRetryFirst)
		return nil
	}
	select {
	case s.ops <- struct{}{}:
	default:
		return nil
	}
	work := s.start
	if ours && s.attempts == 0 {
		work = s.resume
	} else if ours && s.startErr == "" {
		s.startErr = "The Cloudflare Tunnel connector keeps stopping. See the log of the container winterflow-cloudflared."
		s.problemsLocked()
	}
	s.attempts++
	wait := tunnelBackoff(s.attempts)
	s.nextTry = now.Add(wait)
	s.beginOpLocked()
	return func() {
		defer s.endOp()
		ctx, cancel := context.WithTimeout(ctx, tunnelSetBound)
		defer cancel()
		_ = work(ctx) // kept as tunnel.start
		s.mu.Lock()
		s.nextTry = s.now().Add(wait)
		s.mu.Unlock()
	}
}

// tunnelBackoff is the wait after the n-th start in a row (from 1).
func tunnelBackoff(n int) time.Duration {
	d := tunnelRetryFirst
	for ; n > 1 && d < tunnelRetryMax; n-- {
		d *= 2
	}
	return min(d, tunnelRetryMax)
}
