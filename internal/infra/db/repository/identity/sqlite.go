package identity

import (
	"context"

	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
)

type sqliteQuerier struct{}

var _ querier = sqliteQuerier{}

func (sqliteQuerier) lockServer(ctx context.Context, db backend.DBTX, id string) (string, error) {
	return sqlitegen.New(db).LockServerForRekey(ctx, id)
}

func (sqliteQuerier) lockOrganization(ctx context.Context, db backend.DBTX, id string) (string, error) {
	return sqlitegen.New(db).LockOrganizationForRekey(ctx, id)
}

func (sqliteQuerier) server(db backend.DBTX) rekey {
	q := sqlitegen.New(db)
	return rekey{
		copyRow: move(q.CopyServerRow),
		columns: map[string]step{
			"apps.server_id":                      move(q.RekeyAppsServer),
			"app_domains.server_id":               move(q.RekeyAppDomainsServer),
			"alert_events.server_id":              move(q.RekeyAlertEventsServer),
			"alert_overrides.server_id":           move(q.RekeyAlertOverridesServer),
			"alert_states.server_id":              move(q.RekeyAlertStatesServer),
			"cloudflare_hostnames.server_id":      move(q.RekeyCloudflareHostnamesServer),
			"cloudflare_tunnels.server_id":        move(q.RekeyCloudflareTunnelsServer),
			"command_results.server_id":           move(q.RekeyCommandResultsServer),
			"command_runs.server_id":              move(q.RekeyCommandRunsServer),
			"metric_samples.server_id":            move(q.RekeyMetricSamplesServer),
			"secret_requests.server_id":           move(q.RekeySecretRequestsServer),
			"server_capabilities.server_id":       move(q.RekeyServerCapabilitiesServer),
			"server_domains.server_id":            move(q.RekeyServerDomainsServer),
			"server_features.server_id":           move(q.RekeyServerFeaturesServer),
			"server_history_sync.server_id":       move(q.RekeyServerHistorySyncServer),
			"server_index_revs.server_id":         move(q.RekeyServerIndexRevsServer),
			"server_problems.server_id":           move(q.RekeyServerProblemsServer),
			"server_settings.server_id":           move(q.RekeyServerSettingsServer),
			"server_storages.server_id":           move(q.RekeyServerStoragesServer),
			"shared_secret_ciphertexts.server_id": move(q.RekeySharedSecretCiphertextsServer),
			"shared_variables.server_id":          moveNull(q.RekeySharedVariablesServer),
			"template_instances.server_id":        move(q.RekeyTemplateInstancesServer),
			"rollouts.current_server_id":          move(q.RekeyRolloutsServer),
			"server_certificates.server_id":       drop(q.DropServerCertificates),
			"server_registrations.server_id":      drop(q.DropServerRegistrations),
			"agent_enrollments.server_id":         dropNull(q.DropServerEnrollments),
		},
		rest: []namedStep{
			{"rollouts.scope", moveText(q.RekeyRolloutScopesServer)},
			{recoveryAccount, func(ctx context.Context, from, to string) error {
				return q.RekeyRecoveryAccount(ctx, sqlitegen.RekeyRecoveryAccountParams{ToID: to, Provider: RecoveryProvider, FromID: from})
			}},
			{"access_tokens", all(q.DropEveryAccessToken)},
			{"oauth_codes", all(q.DropEveryOauthCode)},
			{"oauth_grants", all(q.DropEveryOauthGrant)},
		},
		dropRow: drop(q.DropServerRow),
	}
}

func (sqliteQuerier) organization(db backend.DBTX) rekey {
	q := sqlitegen.New(db)
	return rekey{
		copyRow: move(q.CopyOrganizationRow),
		columns: map[string]step{
			"servers.organization_id":               move(q.RekeyServersOrganization),
			"alert_events.organization_id":          move(q.RekeyAlertEventsOrganization),
			"alert_rules.organization_id":           move(q.RekeyAlertRulesOrganization),
			"notification_channels.organization_id": move(q.RekeyNotificationChannelsOrganization),
			"organization_users.organization_id":    move(q.RekeyOrganizationUsersOrganization),
			"cloudflare_connections.org_id":         move(q.RekeyCloudflareConnectionsOrganization),
			"cloudflare_grants.org_id":              move(q.RekeyCloudflareGrantsOrganization),
			"cloudflare_hostnames.org_id":           move(q.RekeyCloudflareHostnamesOrganization),
			"cloudflare_oauth_flows.org_id":         move(q.RekeyCloudflareOauthFlowsOrganization),
			"cloudflare_tunnels.org_id":             move(q.RekeyCloudflareTunnelsOrganization),
			"command_results.org_id":                move(q.RekeyCommandResultsOrganization),
			"rollouts.org_id":                       move(q.RekeyRolloutsOrganization),
			"secret_requests.org_id":                move(q.RekeySecretRequestsOrganization),
			"shared_variables.org_id":               move(q.RekeySharedVariablesOrganization),
			"template_instances.org_id":             move(q.RekeyTemplateInstancesOrganization),
			"templates.org_id":                      moveNull(q.RekeyTemplatesOrganization),
		},
		rest:    []namedStep{{"rollouts.scope_key", moveText(q.RekeyRolloutScopeKeysOrganization)}},
		dropRow: drop(q.DropOrganizationRow),
	}
}

func (sqliteQuerier) signIns(db backend.DBTX) []namedStep {
	q := sqlitegen.New(db)
	return []namedStep{
		{"access_tokens", all(q.DropEveryAccessToken)},
		{"oauth_codes", all(q.DropEveryOauthCode)},
		{"oauth_grants", all(q.DropEveryOauthGrant)}, // and with them their spent refresh tokens
		{"oauth_login_states", all(q.DropEveryOauthLoginState)},
		{"cloudflare_oauth_flows", all(q.DropEveryCloudflareOauthFlow)},
		{"secret_requests", all(q.DropEverySecretRequest)},
		{"hub_join_tokens", all(q.DropEveryHubJoinToken)},
		{"agent_enrollments", all(q.DropEveryEnrollment)},
	}
}

func (sqliteQuerier) value(ctx context.Context, db backend.DBTX, name string) (string, error) {
	return sqlitegen.New(db).GetInstallationValue(ctx, name)
}

func (sqliteQuerier) setValue(ctx context.Context, db backend.DBTX, name, value string) error {
	return sqlitegen.New(db).SetInstallationValue(ctx, sqlitegen.SetInstallationValueParams{Name: name, Value: value})
}
