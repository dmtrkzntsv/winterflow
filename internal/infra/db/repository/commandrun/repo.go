// Package commandrun implements port.CommandRunRepository: the API's
// history of app command runs, a copy of the agents' run records.
package commandrun

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/db/backend"
	sqlitegen "winterflow/internal/infra/db/sqlc/gen/sqlite"
	"winterflow/pkg/logger"
)

type (
	runRow       = sqlitegen.CommandRun
	upsertParams = sqlitegen.UpsertCommandRunParams
	liveRow      = sqlitegen.ListLiveCommandRunKeysRow
	lostParams   = sqlitegen.MarkCommandRunLostParams
	pruneParams  = sqlitegen.PruneCommandRunsParams
	appParams    = sqlitegen.ListAppCommandRunsParams
	endedParams  = sqlitegen.ListEndedCommandRunsParams
	liveParams   = sqlitegen.ListLiveCommandRunsParams
	recentParams = sqlitegen.ListServerEndedCommandRunsParams
	lockParams   = sqlitegen.LockAppOnServerParams
)

type querier interface {
	LockServerForRuns(ctx context.Context, db backend.DBTX, serverID string) (string, error)
	LockAppOnServer(ctx context.Context, db backend.DBTX, p lockParams) (string, error)
	UpsertCommandRun(ctx context.Context, db backend.DBTX, p upsertParams) error
	ListLiveCommandRunKeys(ctx context.Context, db backend.DBTX, serverID string) ([]liveRow, error)
	MarkCommandRunLost(ctx context.Context, db backend.DBTX, p lostParams) (int64, error)
	PruneCommandRuns(ctx context.Context, db backend.DBTX, p pruneParams) (int64, error)
	GetAppServer(ctx context.Context, db backend.DBTX, appID string) (string, error)
	ListAppCommandRuns(ctx context.Context, db backend.DBTX, p appParams) ([]runRow, error)
	ListEndedCommandRuns(ctx context.Context, db backend.DBTX, p endedParams) ([]runRow, error)
	ListLiveCommandRuns(ctx context.Context, db backend.DBTX, p liveParams) ([]runRow, error)
	ListServerEndedCommandRuns(ctx context.Context, db backend.DBTX, p recentParams) ([]runRow, error)
}

const (
	// keepEnded is how many ended runs of an app are kept.
	keepEnded = 1000
	// defaultLimit and maxLimit bound a page of ListRuns.
	defaultLimit = 50
	maxLimit     = 100
	// lostError is the error of a run MarkLost ends.
	lostError = "the agent no longer knows this run; its end was not seen"
)

// maxID sorts after every uuid: the first page's cursor.
const maxID = "ffffffff-ffff-ffff-ffff-ffffffffffff"

// Repo is the command runs repository.
type Repo struct {
	tx  *backend.TxManager
	q   querier
	log *logger.Logger
	// uuidIDs: ids are compared as uuid (Postgres).
	uuidIDs bool
}

var _ port.CommandRunRepository = (*Repo)(nil)

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string, log *logger.Logger) (*Repo, error) {
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}, log: log}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}, log: log, uuidIDs: true}, nil
	}
	return nil, fmt.Errorf("command run repository: unknown database driver %q", driver)
}

// UpsertRuns stores the records in one transaction: a record of an app the
// server does not have is dropped (unknownApp). A later start replaces a
// row, an ended record overwrites the same start (but lost, which is only
// concluded, never an end that was seen), a live one only a live row.
// The apps with an ended record are pruned to the newest keepEnded ended
// runs. A record with a run id or status no agent makes is dropped and logged
// (not an unknown app); text is stored as upsertFor cleans it.
func (r *Repo) UpsertRuns(ctx context.Context, serverID string, runs []command.Run) (unknownApp bool, err error) {
	runs = r.droppingInvalid(serverID, runs)
	if len(runs) == 0 {
		return false, nil
	}
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.AppID)
	}
	err = r.tx.WithTx(ctx, func(ctx context.Context) error {
		unknownApp = false
		known, err := r.lockApps(ctx, serverID, ids)
		if err != nil {
			return err
		}
		prune := map[string]bool{}
		for _, run := range runs {
			if !known[run.AppID] {
				unknownApp = true
				continue
			}
			p, err := upsertFor(serverID, run)
			if err != nil {
				return err
			}
			if err := r.q.UpsertCommandRun(ctx, r.tx.Querier(ctx), p); err != nil {
				return err
			}
			if run.EndedAt != nil {
				prune[run.AppID] = true
			}
		}
		return r.prune(ctx, serverID, prune)
	})
	return unknownApp, err
}

// LiveRuns lists the server's runs stored as live, by app and run id.
func (r *Repo) LiveRuns(ctx context.Context, serverID string) ([]command.RunKey, error) {
	if !r.validID(serverID) {
		return nil, nil
	}
	rows, err := r.q.ListLiveCommandRunKeys(ctx, r.tx.Querier(ctx), serverID)
	if err != nil {
		return nil, err
	}
	out := make([]command.RunKey, 0, len(rows))
	for _, row := range rows {
		out = append(out, command.RunKey{AppID: row.AppID, RunID: row.RunID, StartedAt: fromMilli(row.StartedAt)})
	}
	return out, nil
}

// MarkLost ends the runs among keys that are still live with that start
// (compared in milliseconds) as lost at at, then prunes their apps. Keys of
// apps the server does not have are skipped.
func (r *Repo) MarkLost(ctx context.Context, serverID string, keys []command.RunKey, at time.Time) error {
	if len(keys) == 0 {
		return nil
	}
	ids := make([]string, 0, len(keys))
	for _, k := range keys {
		ids = append(ids, k.AppID)
	}
	end := at.UnixMilli()
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		known, err := r.lockApps(ctx, serverID, ids)
		if err != nil {
			return err
		}
		prune := map[string]bool{}
		for _, k := range keys {
			if !known[k.AppID] {
				continue
			}
			n, err := r.q.MarkCommandRunLost(ctx, r.tx.Querier(ctx), lostParams{
				EndedAt: &end, Error: lostError, ServerID: serverID, AppID: k.AppID,
				RunID: k.RunID, StartedAt: k.StartedAt.UnixMilli(),
			})
			if err != nil {
				return err
			}
			if n > 0 {
				prune[k.AppID] = true
			}
		}
		return r.prune(ctx, serverID, prune)
	})
}

// lockApps reads the server's rows of the given apps in app id order,
// locking them on Postgres: the existence check, and what serializes one
// app's writes and pruning. The server's row is locked first, in the order
// its deletion takes them. ctx must carry the caller's transaction.
func (r *Repo) lockApps(ctx context.Context, serverID string, appIDs []string) (map[string]bool, error) {
	uniq := make([]string, 0, len(appIDs))
	seen := make(map[string]bool, len(appIDs))
	for _, id := range appIDs {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	sort.Strings(uniq)
	known := make(map[string]bool, len(uniq))
	if !r.validID(serverID) {
		return known, nil
	}
	if _, err := r.q.LockServerForRuns(ctx, r.tx.Querier(ctx), serverID); errors.Is(err, sql.ErrNoRows) {
		return known, nil
	} else if err != nil {
		return nil, err
	}
	for _, id := range uniq {
		if id == "" || !r.validID(id) {
			continue
		}
		_, err := r.q.LockAppOnServer(ctx, r.tx.Querier(ctx), lockParams{AppID: id, ServerID: serverID})
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		known[id] = true
	}
	return known, nil
}

// prune deletes each app's ended runs beyond the newest keepEnded, in app
// id order.
func (r *Repo) prune(ctx context.Context, serverID string, apps map[string]bool) error {
	ids := make([]string, 0, len(apps))
	for id := range apps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if _, err := r.q.PruneCommandRuns(ctx, r.tx.Querier(ctx), pruneParams{ServerID: serverID, AppID: id, Keep: keepEnded}); err != nil {
			return err
		}
	}
	return nil
}

// cursor is a position in the history's order.
type cursor struct {
	StartedAt int64
	ServerID  string
	AppID     string
	RunID     string
}

func (c cursor) encode() string {
	raw, _ := json.Marshal([]any{c.StartedAt, c.ServerID, c.AppID, c.RunID})
	return base64.RawURLEncoding.EncodeToString(raw)
}

var errBadCursor = model.Rejected("invalid cursor")

func decodeCursor(s string) (cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return cursor{}, errBadCursor
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) != 4 {
		return cursor{}, errBadCursor
	}
	var c cursor
	if json.Unmarshal(parts[0], &c.StartedAt) != nil || json.Unmarshal(parts[1], &c.ServerID) != nil ||
		json.Unmarshal(parts[2], &c.AppID) != nil || json.Unmarshal(parts[3], &c.RunID) != nil {
		return cursor{}, errBadCursor
	}
	if c.ServerID == "" || c.AppID == "" || c.RunID == "" {
		return cursor{}, errBadCursor
	}
	return c, nil
}

// ListRuns answers a page of the runs on the servers of the user's
// organizations, newest first (started_at, server_id, app_id, run_id, all
// descending), and the next page's cursor ("" at the end).
func (r *Repo) ListRuns(ctx context.Context, f port.CommandRunFilter) ([]port.CommandRun, string, error) {
	if f.UserID == "" {
		return nil, "", errors.New("command runs: a user is required")
	}
	c := cursor{StartedAt: math.MaxInt64, ServerID: maxID, AppID: maxID}
	if f.Cursor != "" {
		var err error
		if c, err = decodeCursor(f.Cursor); err != nil {
			return nil, "", err
		}
		if !r.validID(c.ServerID) || !r.validID(c.AppID) {
			return nil, "", errBadCursor
		}
	}
	// An id that cannot name a row matches nothing.
	if (f.ServerID != "" && !r.validID(f.ServerID)) || (f.AppID != "" && !r.validID(f.AppID)) || !r.validID(f.UserID) {
		return []port.CommandRun{}, "", nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	rows, err := r.list(ctx, f, c, int64(limit+1))
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = cursor{StartedAt: last.StartedAt, ServerID: last.ServerID, AppID: last.AppID, RunID: last.RunID}.encode()
	}
	out := make([]port.CommandRun, 0, len(rows))
	for _, row := range rows {
		run, err := hydrate(row)
		if err != nil {
			return nil, "", err
		}
		out = append(out, run)
	}
	return out, next, nil
}

// list reads one page with the query of the filter's shape, each from its
// own index: live runs (few) from the live index, one app's ended runs from
// the app index, the other ended runs newest first from the ended index.
func (r *Repo) list(ctx context.Context, f port.CommandRunFilter, c cursor, limit int64) ([]runRow, error) {
	q := r.tx.Querier(ctx)
	if f.Live {
		return r.q.ListLiveCommandRuns(ctx, q, liveParams{
			UserID: f.UserID, ServerID: f.ServerID, AppID: f.AppID,
			CStartedAt: c.StartedAt, CServerID: c.ServerID, CAppID: c.AppID, CRunID: c.RunID, RowLimit: limit,
		})
	}
	if f.AppID == "" {
		return r.q.ListEndedCommandRuns(ctx, q, endedParams{
			UserID: f.UserID, ServerID: f.ServerID,
			CStartedAt: c.StartedAt, CServerID: c.ServerID, CAppID: c.AppID, CRunID: c.RunID, RowLimit: limit,
		})
	}
	serverID, err := r.q.GetAppServer(ctx, q, f.AppID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if f.ServerID != "" && !strings.EqualFold(f.ServerID, serverID) {
		return nil, nil
	}
	startedAt, runID := appBound(serverID, f.AppID, c)
	return r.q.ListAppCommandRuns(ctx, q, appParams{
		ServerID: serverID, AppID: f.AppID, UserID: f.UserID,
		CStartedAt: startedAt, CRunID: runID, RowLimit: limit,
	})
}

// appBound turns a cursor over (started_at, server_id, app_id, run_id) into
// the same bound over (started_at, run_id) for one app's rows. A run id is
// never below "", so (t, "") means started_at < t.
func appBound(serverID, appID string, c cursor) (int64, string) {
	mine := strings.ToLower(serverID) + "/" + strings.ToLower(appID)
	theirs := strings.ToLower(c.ServerID) + "/" + strings.ToLower(c.AppID)
	switch {
	case mine == theirs:
		return c.StartedAt, c.RunID
	case mine < theirs && c.StartedAt < math.MaxInt64:
		// This app's rows at the cursor's time sort after it.
		return c.StartedAt + 1, ""
	default:
		return c.StartedAt, ""
	}
}

// validID reports whether id can name a row: Postgres compares ids as uuid,
// so anything else could only fail the statement.
func (r *Repo) validID(id string) bool {
	if !r.uuidIDs {
		return true
	}
	_, err := uuid.Parse(id)
	return err == nil && len(id) == 36
}

// droppingInvalid is runs without the records whose run id or status no
// agent makes, each logged without its content.
func (r *Repo) droppingInvalid(serverID string, runs []command.Run) []command.Run {
	kept := make([]command.Run, 0, len(runs))
	for _, run := range runs {
		reason := ""
		switch {
		case !command.ValidRunID(run.RunID):
			reason = "invalid run id"
		case !run.Status.Known():
			reason = "unknown status"
		}
		if reason != "" {
			if r.log != nil {
				r.log.Warn("command runs: an agent's run record dropped", "server_id", serverID, "reason", reason)
			}
			continue
		}
		kept = append(kept, run)
	}
	return kept
}

// cleanText is an agent's text as a row keeps it: without NUL bytes, which
// Postgres refuses in text (one would fail the whole page).
func cleanText(s string) string { return strings.ReplaceAll(s, "\x00", "") }

// cutBytes cuts s to at most n bytes, never inside a UTF-8 character.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// upsertFor maps an agent record to its row. Times become Unix
// milliseconds; a secret variable keeps its name only. Text loses its NUL
// bytes, and a user or workdir (an older agent bounded neither) is cut to
// command.MaxUserWorkdirBytes.
func upsertFor(serverID string, run command.Run) (upsertParams, error) {
	argv := make([]string, 0, len(run.Argv))
	for _, a := range run.Argv {
		argv = append(argv, cleanText(a))
	}
	rawArgv, err := json.Marshal(argv)
	if err != nil {
		return upsertParams{}, err
	}
	vars := make([]command.RunVariable, 0, len(run.Variables))
	for _, v := range run.Variables {
		v.Name, v.Value = cleanText(v.Name), cleanText(v.Value)
		if v.Secret {
			v.Value = ""
		}
		vars = append(vars, v)
	}
	rawVars, err := json.Marshal(vars)
	if err != nil {
		return upsertParams{}, err
	}
	p := upsertParams{
		ServerID:       serverID,
		AppID:          run.AppID,
		RunID:          run.RunID,
		Command:        cleanText(run.Command),
		Service:        cleanText(run.Service),
		Argv:           string(rawArgv),
		ArgvTruncated:  run.ArgvTruncated,
		RunUser:        cutBytes(cleanText(run.User), command.MaxUserWorkdirBytes),
		Workdir:        cutBytes(cleanText(run.Workdir), command.MaxUserWorkdirBytes),
		Variables:      string(rawVars),
		Status:         string(run.Status),
		StartedAt:      run.StartedAt.UnixMilli(),
		TimeoutSeconds: int64(run.TimeoutSeconds),
		OutputBytes:    run.OutputBytes,
		Truncated:      run.Truncated,
		OutputLost:     run.OutputLost,
		Error:          cleanText(run.Error),
		StartedBy:      cleanText(run.StartedBy),
		StartedByUser:  cleanText(run.StartedByUser),
	}
	if run.ExitCode != nil {
		code := int64(*run.ExitCode)
		p.ExitCode = &code
	}
	if run.EndedAt != nil {
		end := run.EndedAt.UnixMilli()
		p.EndedAt = &end
	}
	return p, nil
}

func hydrate(row runRow) (port.CommandRun, error) {
	run := port.CommandRun{ServerID: row.ServerID, Run: command.Run{
		RunID:          row.RunID,
		AppID:          row.AppID,
		Service:        row.Service,
		Command:        row.Command,
		ArgvTruncated:  row.ArgvTruncated,
		User:           row.RunUser,
		Workdir:        row.Workdir,
		Status:         command.RunStatus(row.Status),
		StartedAt:      fromMilli(row.StartedAt),
		TimeoutSeconds: int(row.TimeoutSeconds),
		OutputBytes:    row.OutputBytes,
		Truncated:      row.Truncated,
		OutputLost:     row.OutputLost,
		StartedBy:      row.StartedBy,
		Error:          row.Error,
		StartedByUser:  row.StartedByUser,
	}}
	if err := json.Unmarshal([]byte(row.Argv), &run.Argv); err != nil {
		return port.CommandRun{}, fmt.Errorf("command run %s: argv: %w", row.RunID, err)
	}
	if err := json.Unmarshal([]byte(row.Variables), &run.Variables); err != nil {
		return port.CommandRun{}, fmt.Errorf("command run %s: variables: %w", row.RunID, err)
	}
	if len(run.Variables) == 0 {
		run.Variables = nil
	}
	if row.ExitCode != nil {
		code := int(*row.ExitCode)
		run.ExitCode = &code
	}
	if row.EndedAt != nil {
		end := fromMilli(*row.EndedAt)
		run.EndedAt = &end
	}
	return run, nil
}

func fromMilli(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
