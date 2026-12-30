package tenancy

import (
	"context"
	"log/slog"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// middleware is the River worker middleware of Middleware.
type middleware struct {
	river.MiddlewareDefaults
	system map[string]bool
	logger *slog.Logger
}

// Middleware runs a job with a non-nil "org_id" in its args in that
// organization (OrgFrom), a job of a kind in system without one, and
// cancels any other job unworked: an organization job never runs without
// its organization.
func Middleware(system map[string]bool, logger *slog.Logger) rivertype.WorkerMiddleware {
	return &middleware{system: system, logger: logger}
}

func (m *middleware) Work(ctx context.Context, job *rivertype.JobRow, doInner func(context.Context) error) error {
	if org, ok := ArgsOrg(job.EncodedArgs); ok {
		return doInner(WithOrg(ctx, org))
	}
	if m.system[job.Kind] {
		return doInner(ctx)
	}
	m.logger.Warn("job without org", "kind", job.Kind, "id", job.ID)
	return river.JobCancel(ErrJobWithoutOrg)
}
