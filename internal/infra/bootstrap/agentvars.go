package bootstrap

import (
	"context"
	"path/filepath"
	"time"

	"winterflow/internal/domain/usecase/sharedvars"
	"winterflow/internal/infra/db"
	serverrepo "winterflow/internal/infra/db/repository/server"
	sharedvarrepo "winterflow/internal/infra/db/repository/sharedvar"
	"winterflow/internal/infra/vars"
	"winterflow/pkg/config"
	"winterflow/pkg/crypto"
	"winterflow/pkg/logger"
)

// takeAgentsVariables makes the shared variables in a standalone's database
// those its agent has, when these are newer: the database may be a copy that was
// restored. It has to run before anything is wired, since a sync would send the
// agent the older ones. Nothing is taken without the agent's file, nor from one
// that can't be read: neither says that there are no variables.
func takeAgentsVariables(ctx context.Context, conn *db.DB, cfg *config.ServerConfig, log *logger.Logger) error {
	dir := filepath.Join(cfg.GetAgentDataDir(), "vars")
	in, present, err := vars.NewStore(dir).ReadFile()
	if err == nil && present {
		err = in.Validate()
	}
	if err != nil {
		log.Warn("The shared variables the agent has can't be read, so the database's are used.", "folder", dir, "error", err)
		return nil
	}
	if !present {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	servers, err := serverrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return err
	}
	serverID, has, err := servers.FirstServerID(ctx)
	if err != nil || !has {
		return err
	}
	repo, err := sharedvarrepo.New(conn.Tx, conn.Driver, log)
	if err != nil {
		return err
	}
	uc := sharedvars.New(&sharedvars.Deps{Repo: repo, Servers: servers, Log: log})
	newer, err := uc.Newer(ctx, serverID, in)
	if err != nil || !newer {
		return err
	}
	orgID, err := uc.ServerOrg(ctx, serverID)
	if err != nil {
		return err
	}
	return conn.Tx.WithTx(ctx, func(ctx context.Context) error {
		// A copy can have an earlier key of this server. Noticed only later, that
		// would delete every secret as one that nobody can open.
		if key, err := crypto.PublicKeyPointFromKeyPath(cfg.GetAgentKeyPath()); err == nil {
			if err := servers.SetPublicKey(ctx, serverID, key); err != nil {
				return err
			}
		}
		if err := uc.Import(ctx, orgID, serverID, in); err != nil {
			return err
		}
		log.Info("The agent's shared variables were newer than the database's, so they were taken.", "revision", in.Revision)
		return nil
	})
}
