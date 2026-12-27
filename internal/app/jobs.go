package app

import (
	"context"
	"log/slog"
	"maps"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/tenancy"
)

// newJobs creates the River client (not started) of the workers and
// periodic jobs registered so far. Nothing is enqueued before it. A job runs
// in the organization of its args (tenancy.Middleware); without one only a
// core system kind or a periodic kind of the modules runs.
func (s *services) newJobs(pool *pgxpool.Pool, logger *slog.Logger) (err error) {
	system := maps.Clone(tenancy.SystemJobs)
	if s.modules != nil {
		maps.Copy(system, s.modules.SystemJobKinds())
	}
	s.Jobs, err = jobs.NewClient(pool, s.workers, s.periodic, logger, tenancy.Middleware(system, logger))
	return err
}

// emailQueue is notify's queue on s.Jobs for identity, support access and the audit
// export, which are built before the River client: the client takes identity's
// idp.recheck worker.
type emailQueue struct {
	s   *services
	box *secretbox.Box
}

func (q emailQueue) EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error {
	return notify.NewQueue(q.s.Jobs, q.box).EnqueueTx(ctx, tx, to, template, data)
}

func (q emailQueue) RehearseTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error {
	return notify.NewQueue(q.s.Jobs, q.box).RehearseTx(ctx, tx, to, template, data)
}

func (q emailQueue) EnqueueRefTx(ctx context.Context, tx pgx.Tx, to, template string, ref uuid.UUID, data map[string]string) error {
	return notify.NewQueue(q.s.Jobs, q.box).EnqueueRefTx(ctx, tx, to, template, ref, data)
}
