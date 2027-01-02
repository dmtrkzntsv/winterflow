package bootstrap

import (
	"context"
	"fmt"
	"time"
	enrollmentrepo "winterflow/internal/infra/db/repository/enrollment"
	historysyncrepo "winterflow/internal/infra/db/repository/historysync"
	hubcertrepo "winterflow/internal/infra/db/repository/hubcert"
	hubtokenrepo "winterflow/internal/infra/db/repository/hubtoken"

	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/alerting"
	notificationsvc "winterflow/internal/domain/service/notification"
	"winterflow/internal/domain/service/status"
	"winterflow/internal/domain/usecase/agentauth"
	"winterflow/internal/domain/usecase/authn"
	"winterflow/internal/domain/usecase/authserver"
	"winterflow/internal/domain/usecase/cloudflare"
	"winterflow/internal/domain/usecase/cmdresult"
	"winterflow/internal/domain/usecase/hubs"
	"winterflow/internal/domain/usecase/oauthlogin"
	"winterflow/internal/domain/usecase/rollouts"
	"winterflow/internal/domain/usecase/secretreq"
	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/domain/usecase/templates"
	"winterflow/internal/infra/db"
	accesstokenrepo "winterflow/internal/infra/db/repository/accesstoken"
	alertrepo "winterflow/internal/infra/db/repository/alert"
	apprepo "winterflow/internal/infra/db/repository/app"
	appdomainrepo "winterflow/internal/infra/db/repository/appdomain"
	authserverrepo "winterflow/internal/infra/db/repository/authserver"
	cloudflarerepo "winterflow/internal/infra/db/repository/cloudflare"
	cmdresultrepo "winterflow/internal/infra/db/repository/cmdresult"
	commandrunrepo "winterflow/internal/infra/db/repository/commandrun"
	metricrepo "winterflow/internal/infra/db/repository/metric"
	oauthloginrepo "winterflow/internal/infra/db/repository/oauthlogin"
	rolloutrepo "winterflow/internal/infra/db/repository/rollout"
	secretreqrepo "winterflow/internal/infra/db/repository/secretreq"
	serverrepo "winterflow/internal/infra/db/repository/server"
	serverdomainrepo "winterflow/internal/infra/db/repository/serverdomain"
	serverindexrepo "winterflow/internal/infra/db/repository/serverindex"
	serversettingsrepo "winterflow/internal/infra/db/repository/serversettings"
	serverstoragerepo "winterflow/internal/infra/db/repository/serverstorage"
	sharedvarrepo "winterflow/internal/infra/db/repository/sharedvar"
	templaterepo "winterflow/internal/infra/db/repository/template"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/transport/bus"
	"winterflow/internal/infra/transport/dispatch"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/util"
)

// WireCore builds the wiring both topologies share: DB-backed repositories and
// services, the notification manager, the command dispatcher, the status
// cache, and the response/events subscribers. The topologies differ only in
// the bus they pass (Redis vs in-process) and the extras they add afterwards
// (standalone: certs, in-process bridge, self-registration; api: nothing).
// The concrete server repository is returned alongside Deps for standalone's
// registration flow, which needs methods beyond the port.
//
// It ends the process when it can't: without this wiring there is nothing to
// run. A connected server's local UI uses wireCore, which answers the error.
func WireCore(ctx context.Context, b bus.Bus, conn *db.DB, cfg *config.ServerConfig, log *logger.Logger, opts ...CoreOption) (*Deps, *serverrepo.Repo) {
	deps, servers, err := wireCore(ctx, b, conn, cfg, log, opts...)
	if err != nil {
		log.Fatalf("wire the core: %v", err)
	}
	return deps, servers
}

func wireCore(ctx context.Context, b bus.Bus, conn *db.DB, cfg *config.ServerConfig, log *logger.Logger, opts ...CoreOption) (*Deps, *serverrepo.Repo, error) {
	var o coreOptions
	for _, opt := range opts {
		opt(&o)
	}
	r, err := newRepos(conn, log)
	if err != nil {
		// Only an unknown driver name fails, which db.Open never returns.
		return nil, nil, fmt.Errorf("wire repositories: %w", err)
	}

	if o.onNewAccount != nil {
		r.user.OnNewAccount(o.onNewAccount)
	}

	nm := notificationsvc.NewNotificationManager(log)
	router := hubs.SingleQueue(cfg)
	var picker *hubs.Picker
	if o.hubRegistry != nil {
		router = hubs.NewRouter(r.server, cfg)
		picker = hubs.NewPicker(o.hubRegistry, r.server, log)
	}
	dispatcher := dispatch.NewManager(b, router, nm, log)
	statusCache := status.NewCache(statusTTL)

	// Metrics: the events sink stores server.metrics samples and the
	// maintenance loop rolls them up and prunes them. Both are off when the
	// API stores no metrics (distributed with METRICS_ENABLED=false); the
	// chart routes then serve empty series.
	latest := metrics.NewLatestStore()
	var ms metricsStore
	var history alerting.History
	if cfg.StoresMetrics() {
		ms = r.metric
		history = r.metric
	}

	tokens := authn.New(r.accessToken, nil)
	results := cmdresult.New(r.cmdResult, log, nil)
	secrets := secretreq.New(secretreq.Deps{Repo: r.secretReq, Orgs: r.user, Servers: r.server, Apps: r.app})
	// Command history: the events sink stores the runs agents publish and
	// catches up from an agent's history when a report shows a gap.
	runs := newRunsSync(ctx, r.commandRun, dispatcher, newStatusFanout(r.server, nm, log), serverExists(r.server), log)
	// The app, domain and storage lists follow the revision the agents
	// report; every usecase that changes one goes through it.
	lists := newListSync(ctx, r.serverIndex, conn.Tx, dispatcher, newStatusFanout(r.server, nm, log), serverExists(r.server), log)
	// What an outage left out of the samples and runs is asked for once the
	// server is back. Not in a process that is a server's own.
	var (
		gaps    *historySync
		samples historyEvents
	)
	if !cfg.IsStandalone() {
		deps := historyDeps{
			times: r.historySync, runs: r.commandRun, dispatch: dispatcher, fan: newStatusFanout(r.server, nm, log),
			has: r.server.ServerHasFeature, exists: serverExists(r.server), log: log,
		}
		if cfg.StoresMetrics() {
			deps.metrics = r.metric
		}
		gaps = newHistorySync(ctx, deps)
		samples = gaps
		lists.stored = gaps.listed
	}
	// Agent settings: the watch keeps the copy current from the agents'
	// events and makes each current answer's problems Inbox entries. Every
	// user of the copy writes through settingsRepo, so the watch sees each
	// answer stored.
	var settingsRepo port.ServerSettingsRepository
	settingsFan := newStatusFanout(r.server, nm, log)
	reconcile := newProblemReconcile(ctx, r.alert, settingsFan, time.Now, log)
	settings := newSettingsWatch(ctx, r.serverSettings,
		newSettingsRead(dispatcher, func() port.ServerSettingsRepository { return settingsRepo }, settingsReadWait, log),
		reconcile, settingsFan.serverSettings, log)
	settings.exists = serverExists(r.server)
	settingsRepo = watchedSettings{ServerSettingsRepository: r.serverSettings, watch: settings}
	jobs := []hourlyJob{
		{name: "access tokens: prune", run: tokens.Prune},
		{name: "command results: sweep", run: results.Sweep},
		{name: "secret requests: sweep", run: secrets.Sweep},
		{name: "command history: forget idle servers", run: runs.prune},
		{name: "server lists: forget idle servers", run: lists.prune},
		{name: "agent settings: forget idle servers", run: settings.prune},
	}
	if gaps != nil {
		jobs = append(jobs, hourlyJob{name: "server history: forget idle servers", run: gaps.prune})
	}
	startHourlyMaintenance(ctx, log, jobs...)
	// What only the owner of the accounts, alert rules and shared variables runs.
	// The interfaces stay nil without it, never typed nils.
	var (
		authServer *authserver.UseCase
		signIns    *oauthlogin.Service
		al         alerts
		observer   alertObserver
		vars       varsDriver
		rules      alertRulesDriver
		publishing *cloudflare.UseCase
		tunnels    tunnelEvents
		instances  *templates.UseCase
		queue      *rollouts.UseCase
	)
	if !o.withoutCloudOwned {
		authServer = newAuthServer(r.authServer, tokens, conn, o, cfg, log)
		// Removing a user revokes their OAuth grants too.
		tokens.SetGrantRevoker(authServer)
		signIns = newSignIns(r.signIn, r.user, o, cfg, log)

		// Alerts: the evaluator rides the events sink (samples, statuses,
		// liveness sweep); the notifier sends through the org's channels.
		al = wireAlerts(ctx, r.alert, history, newStatusFanout(r.server, nm, log), cfg, log)
		observer = al.evaluator
	} else {
		observer = wireLocalAlerts(ctx, r.alert, history, newStatusFanout(r.server, nm, log), log)
	}

	// After the alert warm start: the first rollup tick would otherwise
	// hold SQLite's single connection while Load reads.
	if cfg.StoresMetrics() {
		startMetricsMaintenance(ctx, r.metric, latest, log)
	}

	if err := startResponseSubscriber(ctx, b, dispatcher, cfg, log); err != nil {
		return nil, nil, err
	}
	if !o.withoutCloudOwned {
		vars = newVarsSync(ctx, dispatcher, sharedvars.Deps{
			Repo: r.sharedVar, Servers: r.server, Notifications: nm, Revisions: statusCache, Log: log,
		}, log)
		// Publishing through Cloudflare: one value for the routes, the app
		// saves, the agents' reports and the worker, which StartCloudflare
		// starts once commands can flow.
		publishing = newCloudflare(r, conn, dispatcher, nm, o, cfg, log)
		tunnels = publishing
	}
	var known *knownServers
	if !cfg.IsStandalone() {
		known = newKnownServers(r.server)
	}
	alertRules := port.AlertRepository(cloudRules{r.alert})
	if !o.withoutCloudOwned {
		rulesSync := newAlertsSync(ctx, dispatcher, r.alert, r.server.ServerHasFeature, log)
		rules, alertRules = rulesSync, syncedAlerts{AlertRepository: r.alert, sync: rulesSync}
	}
	syncs := indexSyncs{
		newDomainSync(ctx, dispatcher, r.serverDomain, lists, log),
		newStorageSync(ctx, dispatcher, r.serverStorage, lists, log),
		newSettingsSync(ctx, dispatcher, settingsRepo, r.server.ServerHasFeature, log),
	}
	if gaps != nil {
		syncs = append(syncs, gaps)
	}
	if err := startEventsSubscriber(ctx, b, statusCache, r.server, nm, known, cfg, log, syncs,
		vars, rules, ms, latest, observer, runs, lists, samples, settings, tunnels); err != nil {
		return nil, nil, err
	}

	// The rollout queue is built here (one value for the routes and the
	// worker) but its worker is NOT started: its first pass may claim a
	// rollout whose lease expired and dispatch at once, which is lost while
	// nothing consumes the request queue (standalone: the in-process bridge).
	// Each topology calls StartRollouts once commands can flow.
	if !o.withoutCloudOwned {
		instances = newInstances(r, dispatcher, lists, publishing, statusCache, log)
		queue = newRollouts(r, instances, dispatcher, statusCache, nm, o.rolloutTiming, log)
	}

	// Distributed only: hubs ask the API whether a connecting agent's
	// certificate is still its server's active one, and a deleted server's
	// agent is dropped by a broadcast. Standalone has no hubs.
	var revoker port.Revoker
	if !cfg.IsStandalone() {
		if err := agentauth.StartResponder(ctx, b, cfg, r.server, log); err != nil {
			return nil, nil, fmt.Errorf("failed to subscribe to %s: %w", cfg.GetHubRequestsChannel(), err)
		}
		revoker = agentauth.NewBusRevoker(b, cfg)
	}

	return &Deps{
		Log:                      log,
		Cfg:                      cfg,
		Background:               ctx,
		UserService:              r.user,
		Authn:                    tokens,
		SignIns:                  signIns,
		AuthServer:               authServer,
		ServerRepository:         r.server,
		OrgMembers:               r.server,
		AppRepository:            r.app,
		AppDomainRepository:      r.appDomain,
		ServerDomainRepository:   r.serverDomain,
		ServerStorageRepository:  r.serverStorage,
		ServerLists:              lists,
		ServerSettingsRepository: settingsRepo,
		SharedVariableRepository: r.sharedVar,
		TemplateRepository:       r.template,
		CatalogRepository:        r.template,
		Instances:                instances,
		Rollouts:                 queue,
		Cloudflare:               publishing,
		CommandResults:           results,
		CommandRunRepository:     r.commandRun,
		SecretRequestRepository:  r.secretReq,
		SecretRequests:           secrets,
		CommandDispatcher:        dispatcher,
		NotificationManager:      nm,
		StatusCache:              statusCache,
		MetricRepository:         r.metric,
		LatestMetrics:            latest,
		knownServers:             known,
		AlertRepository:          alertRules,
		AlertNotifier:            al.notifier,
		ChannelBox:               al.box,
		HubPicker:                picker,
		EnrollmentRepository:     r.enrollment,
		HubTokenRepository:       r.hubToken,
		HubCertRepository:        r.hubCert,
		Revoker:                  revoker,
	}, r.server, nil
}

// serverExists answers whether a server is still there: not deleted, and not
// gone from the cloud.
func serverExists(l serverLookup) func(ctx context.Context, serverID string) (bool, error) {
	return func(ctx context.Context, serverID string) (bool, error) {
		_, err := l.ServerHub(ctx, serverID)
		return inCloud(err)
	}
}

// repos are the DB repositories, built for the connection's driver.
type repos struct {
	user           *userrepo.Repo
	accessToken    *accesstokenrepo.Repo
	signIn         *oauthloginrepo.Repo
	authServer     *authserverrepo.Repo
	server         *serverrepo.Repo
	app            *apprepo.Repo
	appDomain      *appdomainrepo.Repo
	serverDomain   *serverdomainrepo.Repo
	serverStorage  *serverstoragerepo.Repo
	serverIndex    *serverindexrepo.Repo
	serverSettings *serversettingsrepo.Repo
	metric         *metricrepo.Repo
	sharedVar      *sharedvarrepo.Repo
	template       *templaterepo.Repo
	rollout        *rolloutrepo.Repo
	alert          *alertrepo.Repo
	enrollment     *enrollmentrepo.Repo
	hubToken       *hubtokenrepo.Repo
	hubCert        *hubcertrepo.Repo
	cmdResult      *cmdresultrepo.Repo
	commandRun     *commandrunrepo.Repo
	historySync    *historysyncrepo.Repo
	secretReq      *secretreqrepo.Repo
	cloudflare     *cloudflarerepo.Repo
}

func newRepos(conn *db.DB, log *logger.Logger) (repos, error) {
	var (
		r   repos
		err error
	)
	if r.user, err = userrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.accessToken, err = accesstokenrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.signIn, err = oauthloginrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.authServer, err = authserverrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.server, err = serverrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.app, err = apprepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.appDomain, err = appdomainrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.serverDomain, err = serverdomainrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.serverStorage, err = serverstoragerepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.serverIndex, err = serverindexrepo.New(conn.Tx, conn.Driver, r.app, r.appDomain, r.serverDomain, r.serverStorage); err != nil {
		return r, err
	}
	if r.serverSettings, err = serversettingsrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.metric, err = metricrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.sharedVar, err = sharedvarrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.template, err = templaterepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.rollout, err = rolloutrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.alert, err = alertrepo.New(conn.Tx, conn.Driver, log, util.GenerateID); err != nil {
		return r, err
	}
	if r.enrollment, err = enrollmentrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.hubToken, err = hubtokenrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.hubCert, err = hubcertrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.cmdResult, err = cmdresultrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.commandRun, err = commandrunrepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	if r.historySync, err = historysyncrepo.New(conn.Tx, conn.Driver); err != nil {
		return r, err
	}
	if r.cloudflare, err = cloudflarerepo.New(conn.Tx, conn.Driver, log); err != nil {
		return r, err
	}
	r.secretReq, err = secretreqrepo.New(conn.Tx, conn.Driver)
	return r, err
}
