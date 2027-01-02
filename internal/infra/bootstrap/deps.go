package bootstrap

import (
	"context"

	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/alerting"
	"winterflow/internal/domain/service/status"
	"winterflow/internal/domain/usecase/agenthub"
	"winterflow/internal/domain/usecase/agentleave"
	"winterflow/internal/domain/usecase/authn"
	"winterflow/internal/domain/usecase/authserver"
	"winterflow/internal/domain/usecase/cloudflare"
	"winterflow/internal/domain/usecase/cmdresult"
	"winterflow/internal/domain/usecase/enrollment"
	"winterflow/internal/domain/usecase/hubjoin"
	"winterflow/internal/domain/usecase/hubs"
	"winterflow/internal/domain/usecase/oauthlogin"
	"winterflow/internal/domain/usecase/rollouts"
	"winterflow/internal/domain/usecase/secretreq"
	"winterflow/internal/domain/usecase/templates"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
	"winterflow/pkg/secretbox"
)

// Deps holds the fully-constructed dependencies a web server needs to run.
//
// Each binary (standalone, api, …) builds a Deps with the implementations that
// fit its topology — DB-backed services for standalone, Redis/Bus-backed
// services for the distributed API — and hands the same struct to web.NewServer.
// There is intentionally no factory abstraction: wiring happens once, in plain
// constructor calls, inside the Bootstrap* functions.
type Deps struct {
	Log *logger.Logger
	Cfg *config.ServerConfig
	// Background is the context the core runs under (appuc.Deps.Background).
	Background context.Context

	// Database is the server's own database, nil for one in Postgres.
	Database *Database

	UserService port.UserService
	// Authn issues, authenticates and revokes access tokens (sessions,
	// PATs, OAuth access tokens).
	Authn *authn.UseCase
	// SignIns runs sign-in with Google, Apple or an OIDC provider and the
	// linked identities.
	SignIns *oauthlogin.Service
	// AuthServer is the OAuth authorization server MCP clients sign in
	// to; disabled (Enabled false) unless WEB_URL is a usable origin.
	AuthServer       *authserver.UseCase
	ServerRepository port.ServerRepository
	// OrgMembers lists an organization's members, for notices to the
	// whole organization.
	OrgMembers interface {
		GetOrgUserIDs(ctx context.Context, orgID string) ([]string, error)
	}
	AppRepository       port.AppRepository
	AppDomainRepository port.AppDomainRepository
	// ServerDomainRepository indexes each server's domain registrations.
	ServerDomainRepository port.ServerDomainRepository
	// ServerStorageRepository indexes each server's storages (no secrets).
	ServerStorageRepository port.ServerStorageRepository
	// ServerLists keeps the three lists above in step with the agents; every
	// usecase that changes one is given it.
	ServerLists port.ServerLists
	// ServerSettingsRepository mirrors each agent's settings file.
	ServerSettingsRepository port.ServerSettingsRepository
	// SharedVariableRepository stores org- and server-level shared variables.
	SharedVariableRepository port.SharedVariableRepository
	// TemplateRepository stores templates, their revisions and instances.
	TemplateRepository port.TemplateRepository
	// CatalogRepository is the same repository as the catalog sync sees
	// it (StartCatalog).
	CatalogRepository port.CatalogRepository
	// Instances is the templates usecase the instance routes and the
	// rollout queue's upgrade steps share.
	Instances *templates.UseCase
	// Rollouts is the rollout queue WireCore builds; its worker is started
	// by StartRollouts once commands can flow (after the in-process bridge
	// or the response subscriber). Every handler that queues a rollout must
	// use this one value (its Wake reaches that worker).
	Rollouts *rollouts.UseCase
	// Cloudflare publishes apps through Cloudflare tunnels. WireCore builds
	// it; its worker is started by StartCloudflare. Everything that saves an
	// app takes it as TunnelClaims.
	Cloudflare *cloudflare.UseCase
	// CommandResults records the commands MCP tools dispatch and their
	// outcomes (swept hourly by WireCore's maintenance loop).
	CommandResults *cmdresult.Store
	// CommandRunRepository is the API's command history, filled by the
	// events sink from the runs agents publish.
	CommandRunRepository port.CommandRunRepository
	// SecretRequestRepository stores secret links; SecretRequests is the
	// usecase over it the link page's routes use (swept hourly by
	// WireCore's maintenance loop). The MCP tools build their own over the
	// repository, with an agent read of the app's secret variables.
	SecretRequestRepository port.SecretRequestRepository
	SecretRequests          *secretreq.UseCase
	CommandDispatcher       port.CommandDispatcher
	NotificationManager     port.NotificationManager
	StatusCache             *status.Cache
	// MetricRepository serves the monitoring charts; LatestMetrics holds
	// each server's newest host sample for the dashboard.
	MetricRepository port.MetricRepository
	LatestMetrics    *metrics.LatestStore
	// knownServers is what the events consumer lets in; nil in standalone.
	knownServers *knownServers
	// AlertRepository stores channels, rules, overrides, states and
	// history; AlertNotifier sends (the Test button uses it directly).
	AlertRepository port.AlertRepository
	AlertNotifier   *alerting.Notifier
	// ChannelBox encrypts channel URLs; nil when ENCRYPTION_KEY is unset
	// (saving or testing a channel then answers 400).
	ChannelBox *secretbox.Box
	// HubPicker assigns an enrolling server its hub from the live hub list;
	// nil in standalone (no hubs).
	HubPicker *hubs.Picker
	// EnrollmentRepository stores agent enrollments; Enrollment is the
	// usecase over it, wired by BootstrapAPI only (nil in standalone, where
	// the enroll routes are not mounted and codes come from registrations).
	EnrollmentRepository port.EnrollmentRepository
	Enrollment           *enrollment.UseCase
	// HubTokenRepository stores hub join tokens; HubJoin is the usecase
	// over it, wired by BootstrapAPI only (nil in standalone, where the hub
	// enroll route is not mounted).
	HubTokenRepository port.HubTokenRepository
	HubJoin            *hubjoin.UseCase
	// HubCertRepository records the hub certificates the API trusts;
	// agents pin the active set (enrollment status, agent hub answers).
	// Built in both topologies, used only where those usecases are wired.
	HubCertRepository port.HubCertRepository
	// AgentHub answers agents asking which hub to connect to; wired by
	// BootstrapAPI only (nil in standalone, where its route is not mounted).
	AgentHub *agenthub.UseCase
	// AgentLeave takes a server out of the cloud when its agent asks for it;
	// wired by BootstrapAPI only (nil in standalone, where its route is not
	// mounted).
	AgentLeave *agentleave.UseCase
	// Revoker tells the hubs to drop a deleted server's agent. Nil until
	// the bus implementation is wired (distributed) and in standalone.
	Revoker port.Revoker
	// Console is set only in the local UI of a connected server
	// (BootstrapConsole).
	Console *Console
}
