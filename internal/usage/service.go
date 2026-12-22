package usage

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// maxDays is the longest period GetUsage answers: the days a row is kept.
const maxDays = int(Retention / (24 * time.Hour))

// Service implements werbotv1connect.UsageServiceHandler.
type Service struct {
	pool       *pgxpool.Pool
	windowDays int
}

// NewService returns a Service whose default period is windowDays UTC days,
// the window of the plan limits.
func NewService(pool *pgxpool.Pool, windowDays int) *Service {
	return &Service{pool: pool, windowDays: windowDays}
}

// Since returns the start of the default period that ends on the day of to,
// that day included.
func (s *Service) Since(to time.Time) time.Time { return to.UTC().AddDate(0, 0, 1-s.windowDays) }

// report is who was active in a period.
type report struct {
	Counts
	Subjects []Subject
}

// reader returns the caller, who must be an owner or admin and no agent.
func reader(ctx context.Context) (principal.Principal, error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err == nil && p.IsAgent() {
		err = apperr.ErrPermissionDenied
	}
	return p, err
}

// report reads who was active in the organization of p on the days from … to;
// a nil end was left out.
func (s *Service) report(ctx context.Context, p principal.Principal, from, to *time.Time) (report, error) {
	var out report
	first, last, err := s.period(from, to, time.Now())
	if err != nil {
		return out, err
	}
	err = dbx.InOrgReadOnly(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		out.Subjects, err = Subjects(ctx, tx, p.OrgID, first, last)
		return err
	})
	out.Counts = count(out.Subjects)
	return out, err
}

// count is Active for subjects already listed: one read of the rows.
func count(subjects []Subject) (c Counts) {
	for _, s := range subjects {
		if s.Kind == KindHuman {
			c.Humans++
		} else {
			c.Agents++
		}
	}
	return c
}

// period fills the ends a request left out, the end with now, and checks the
// result.
func (s *Service) period(from, to *time.Time, now time.Time) (first, last time.Time, err error) {
	last = now
	if to != nil {
		last = *to
	}
	first = s.Since(last)
	if from != nil {
		first = *from
	}
	switch {
	case last.Before(first):
		err = fmt.Errorf("to must not be before from: %w", apperr.ErrInvalidArgument)
	case first.Before(last.UTC().AddDate(0, 0, 1-maxDays).Truncate(24 * time.Hour)):
		err = fmt.Errorf("period must not exceed %d days: %w", maxDays, apperr.ErrInvalidArgument)
	}
	return first, last, err
}
