package app

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/gateway"
)

// orgCheckInterval is how often a running embedded gateway asks whether its
// organization still exists; tests shorten it.
var orgCheckInterval = time.Minute

// run runs the gateway until ctx ends, it fails or its organization is purged;
// gone reports the last.
func (j *embeddedJoin) run(ctx context.Context, gcfg gateway.Config) (gone bool, err error) {
	runCtx, cancel := context.WithCancel(ctx)
	var watch sync.WaitGroup
	watch.Go(func() {
		for sleep(runCtx, orgCheckInterval) {
			if j.gone(runCtx, gcfg.DataDir) {
				cancel()
			}
		}
	})
	err = runGateway(runCtx, gcfg, j.logger)
	cancel()
	watch.Wait()
	return j.gone(ctx, gcfg.DataDir), err
}

// takesGateways reports whether org is active, so that a join token of it can work.
// It is true too when the database does not answer: the token stays.
func (j *embeddedJoin) takesGateways(ctx context.Context, org uuid.UUID) bool {
	active := true
	err := lookUp(ctx, j.pool, &active, "SELECT EXISTS (SELECT 1 FROM organization WHERE id = $1 AND state = 'active')", org)
	return err != nil || active
}

// gone reports whether the database says that the organization stored with the
// identity in dataDir does not exist: its purge has ended. Anything else is no
// reason to forget the identity: a database that does not answer, or an instance
// that somebody deleted on the Gateways page to keep this gateway out: that one
// enrolls again only when its certificate expires. An identity from before the
// organization was stored stays too, with a warning when its instance is missing.
func (j *embeddedJoin) gone(ctx context.Context, dataDir string) bool {
	id, org := gateway.StoredIdentity(dataDir)
	if id == uuid.Nil || org == uuid.Nil && j.warned {
		return false
	}
	exists, sql, arg := true, "SELECT EXISTS (SELECT 1 FROM organization WHERE id = $1)", org
	if org == uuid.Nil {
		sql, arg = "SELECT EXISTS (SELECT 1 FROM gateway_instance WHERE id = $1)", id
	}
	if err := lookUp(ctx, j.pool, &exists, sql, arg); err != nil {
		if ctx.Err() == nil {
			j.logger.Warn("embedded gateway: organization lookup failed, the identity stays", "error", err)
		}
		return false
	}
	if org == uuid.Nil && !exists {
		j.warned = true
		j.logger.Warn("embedded gateway: its instance was deleted and its identity names no organization, so it stays out until its certificate expires; to enroll it at once, delete gateway.json in its data directory and restart the server",
			"data_dir", dataDir)
	}
	return org != uuid.Nil && !exists
}
