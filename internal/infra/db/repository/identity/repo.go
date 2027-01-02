// Package identity moves everything the database holds about a server, or an
// organization, to another id. A server gets a new id when it is connected to
// Winterflow cloud, and its local organization takes the cloud's when it is
// disconnected.
package identity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"

	"winterflow/internal/infra/db/backend"
)

// RecoveryProvider is the provider of the account behind a server's recovery
// keys, whose external id is the server's id. It is no sign-in provider's
// name, so nobody signs in to that account but with a recovery key.
const RecoveryProvider = "recovery-key"

// What a move refuses before it changes anything.
var (
	ErrMissing = errors.New("the database has no row with this id")
	ErrExists  = errors.New("the database already has a row with the new id")
)

// step is one statement of a move.
type step func(ctx context.Context, from, to string) error

// namedStep is a step with what its error says it was doing.
type namedStep struct {
	name string
	do   step
}

const recoveryAccount = "user_connected_accounts.external_id"

// rekey is one kind of move. The row itself is copied first and deleted last:
// the foreign keys want the new one before anything names it, and would delete
// whatever still names the old one.
type rekey struct {
	copyRow step
	// columns has every column of the schema that names the id, as
	// "table.column", with what becomes of it. TestRekeyKnowsEveryColumn
	// compares it with the schema.
	columns map[string]step
	// rest is for what the names of the columns don't tell.
	rest    []namedStep
	dropRow step
}

type querier interface {
	lockServer(ctx context.Context, db backend.DBTX, id string) (string, error)
	lockOrganization(ctx context.Context, db backend.DBTX, id string) (string, error)
	server(db backend.DBTX) rekey
	organization(db backend.DBTX) rekey
	// signIns empties every table somebody could sign in with, or finish
	// something begun as somebody.
	signIns(db backend.DBTX) []namedStep
	value(ctx context.Context, db backend.DBTX, name string) (string, error)
	setValue(ctx context.Context, db backend.DBTX, name, value string) error
}

// Repo moves ids.
type Repo struct {
	tx *backend.TxManager
	q  querier
}

// New builds the repository for driver (backend.SQLite or backend.Postgres).
func New(tx *backend.TxManager, driver string) (*Repo, error) {
	switch driver {
	case backend.SQLite:
		return &Repo{tx: tx, q: sqliteQuerier{}}, nil
	case backend.Postgres:
		return &Repo{tx: tx, q: pgsqlQuerier{}}, nil
	}
	return nil, fmt.Errorf("identity repository: unknown database driver %q", driver)
}

// RekeyServer moves a server and its history to another id, in one
// transaction. Its registrations, enrollments and certificates are the old
// id's and go, and so does everybody's sign-in: every access token, and the
// OAuth grants and codes that new ones are made from.
//
// It must run before the server's traffic starts: a row that is written under
// the old id meanwhile, in a table without a foreign key to servers, stays
// behind.
//
// Known limit: template_instances.request_hash was made with the old id and
// can't be made again, so a create that is sent once more with its key is
// refused instead of answered.
func (r *Repo) RekeyServer(ctx context.Context, from, to string) error {
	if err := r.move(ctx, r.q.lockServer, r.q.server, from, to); err != nil {
		return fmt.Errorf("move server %s to %s: %w", from, to, err)
	}
	return nil
}

// RekeyOrganization moves an organization and all it has to another id, in one
// transaction. Nobody is signed out.
func (r *Repo) RekeyOrganization(ctx context.Context, from, to string) error {
	if err := r.move(ctx, r.q.lockOrganization, r.q.organization, from, to); err != nil {
		return fmt.Errorf("move organization %s to %s: %w", from, to, err)
	}
	return nil
}

// EndEverySignIn signs everybody out and ends what was begun as somebody: every
// access token, the OAuth grants and codes, sign-ins under way, secret links and
// what servers and hubs join with. Passwords and sign-in providers stay.
func (r *Repo) EndEverySignIn(ctx context.Context) error {
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		for _, s := range r.q.signIns(r.tx.Querier(ctx)) {
			if err := s.do(ctx, "", ""); err != nil {
				return fmt.Errorf("empty %s: %w", s.name, err)
			}
		}
		return nil
	})
}

// disconnectID is the name that the last disconnect has in the table
// installation.
const disconnectID = "disconnect_id"

// DisconnectID is the disconnect from the cloud that gave this database its
// owner, "" when there was none.
func (r *Repo) DisconnectID(ctx context.Context) (string, error) {
	id, err := r.q.value(ctx, r.tx.Querier(ctx), disconnectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// SetDisconnectID writes down that the disconnect id gave this database its
// owner.
func (r *Repo) SetDisconnectID(ctx context.Context, id string) error {
	return r.q.setValue(ctx, r.tx.Querier(ctx), disconnectID, id)
}

func (r *Repo) move(ctx context.Context, lock func(context.Context, backend.DBTX, string) (string, error),
	plan func(backend.DBTX) rekey, from, to string) error {
	if from == to {
		return nil
	}
	return r.tx.WithTx(ctx, func(ctx context.Context) error {
		db := r.tx.Querier(ctx)
		if _, err := lock(ctx, db, from); errors.Is(err, sql.ErrNoRows) {
			return ErrMissing
		} else if err != nil {
			return err
		}
		if _, err := lock(ctx, db, to); err == nil {
			return ErrExists
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		p := plan(db)
		if err := p.copyRow(ctx, from, to); err != nil {
			return fmt.Errorf("copy the row: %w", err)
		}
		for _, column := range slices.Sorted(maps.Keys(p.columns)) {
			if err := p.columns[column](ctx, from, to); err != nil {
				return fmt.Errorf("%s: %w", column, err)
			}
		}
		for _, s := range p.rest {
			if err := s.do(ctx, from, to); err != nil {
				return fmt.Errorf("%s: %w", s.name, err)
			}
		}
		if err := p.dropRow(ctx, from, to); err != nil {
			return fmt.Errorf("delete the old row: %w", err)
		}
		return nil
	})
}

// move, moveNull (a nullable column) and moveText (a part of a text) make a
// step of a generated query; the order of the fields is that of its arguments.

func move[P ~struct{ ToID, FromID string }](q func(context.Context, P) error) step {
	return func(ctx context.Context, from, to string) error {
		return q(ctx, P{ToID: to, FromID: from})
	}
}

func moveNull[P ~struct{ ToID, FromID *string }](q func(context.Context, P) error) step {
	return func(ctx context.Context, from, to string) error {
		return q(ctx, P{ToID: &to, FromID: &from})
	}
}

func moveText[P ~struct{ FromID, ToID string }](q func(context.Context, P) error) step {
	return func(ctx context.Context, from, to string) error {
		return q(ctx, P{FromID: from, ToID: to})
	}
}

// drop deletes what has the old id, dropNull where the column is nullable, all
// every row.

func drop(q func(context.Context, string) error) step {
	return func(ctx context.Context, from, _ string) error { return q(ctx, from) }
}

func dropNull(q func(context.Context, *string) error) step {
	return func(ctx context.Context, from, _ string) error { return q(ctx, &from) }
}

func all(q func(context.Context) error) step {
	return func(ctx context.Context, _, _ string) error { return q(ctx) }
}
