package oidclogin

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// idp.recheck runs every RecheckInterval over the links not checked for
// RecheckAfter, which it claims RecheckBatch at a time: an IdP refusal ends the
// user's sessions within 1 h.
const (
	RecheckInterval = 10 * time.Minute
	RecheckAfter    = 50 * time.Minute
	RecheckBatch    = 100
)

// ErrIdPRejected means an IdP refused a user's refresh token (invalid_grant).
var ErrIdPRejected = errors.New("identity provider rejected the user") //nolint:revive // name fixed by contract

// Recheck claims the links not checked for RecheckAfter and
// refreshes them at their IdPs (the idp.recheck job, identity.LinkCheck). A new refresh token is
// stored sealed; an explicit invalid_grant revokes the user's sessions and ends
// the support access to other organizations; an
// unreachable IdP (network, timeout, 5xx, discovery) keeps the sessions and
// its links wait for the next window. It returns store errors, also those of
// single links, after the check of the others.
func Recheck(ctx context.Context, store IdPStore, s *identity.Service, cfg Config) error {
	c := newChecker(store, s, cfg)
	return identity.LinkCheck[Link]{
		ID: func(l Link) identity.LinkID { return identity.LinkID{IDP: l.IdPID, Subject: l.Subject} },
		Claim: func(ctx context.Context) ([]Link, error) {
			links, err := store.StaleLinks(ctx, RecheckAfter, RecheckBatch)
			if err != nil { // River logs the error of a job as information only
				slog.Default().Warn("idp recheck: links", "err", err)
			}
			return links, err
		},
		Check: func(ctx context.Context, l Link) error {
			_, err := c.check(ctx, l)
			return err
		},
		Release: c.release,
	}.Run(ctx)
}

// RecheckUser claims and refreshes the links of userID in orgID not checked
// for RecheckAfter. It returns ErrIdPRejected once an IdP refused one (the
// user's sessions are revoked by then); an unreachable IdP and store errors
// are logged and give nil, so a CLI renewal proceeds.
func RecheckUser(ctx context.Context, store IdPStore, s *identity.Service, cfg Config, orgID, userID uuid.UUID) error {
	links, err := store.UserStaleLinks(ctx, orgID, userID, RecheckAfter)
	if err != nil {
		slog.Default().Warn("idp recheck: links", "org_id", orgID, "user_id", userID, "err", err)
	}
	c := newChecker(store, s, cfg)
	for _, l := range links {
		rejected, err := c.check(ctx, l) // logged by check
		if errors.Is(err, identity.ErrNotSignedOut) {
			if err := c.release(ctx, l); err != nil {
				slog.Default().Warn("idp recheck: store", "org_id", orgID, "user_id", userID, "err", err)
			}
		}
		if rejected {
			return ErrIdPRejected
		}
	}
	return nil
}

// checker refreshes links; each IdP is looked up and discovered once, as its
// first link is checked alone (identity.LinkCheck).
type checker struct {
	store   IdPStore
	svc     *identity.Service
	cfg     Config
	parties sync.Map // of party by the id of the IdP
}

// party is the relying party of an IdP: err says that the IdP could not be read
// from the store, down that it did not answer.
type party struct {
	rp        rp.RelyingParty
	err, down error
}

func newChecker(store IdPStore, s *identity.Service, cfg Config) *checker {
	return &checker{store: store, svc: s, cfg: cfg}
}

// check refreshes l at its IdP. rejected reports an invalid_grant (the
// user's sessions revoked unless err says otherwise); an unreachable IdP is
// logged and gives identity.ErrNoAnswer; any other err is a store error, logged too.
func (c *checker) check(ctx context.Context, l Link) (rejected bool, err error) {
	rejected, err = c.refresh(ctx, l)
	if err != nil && !errors.Is(err, identity.ErrNoAnswer) {
		slog.Default().Warn("idp recheck: store", "org_id", l.OrgID, "idp_id", l.IdPID, "user_id", l.UserID, "err", err)
	}
	return rejected, err
}

func (c *checker) refresh(ctx context.Context, l Link) (rejected bool, err error) {
	p := c.party(ctx, l.IdPID)
	switch {
	case p.err != nil:
		return false, p.err
	case p.down != nil:
		unreachable(l, p.down)
		return false, identity.ErrNoAnswer
	}
	tokens, err := rp.RefreshTokens[*oidc.IDTokenClaims](ctx, p.rp, l.Refresh, "", "")
	if err == nil {
		return false, c.store.UpdateLink(ctx, l, optional(tokens.RefreshToken), time.Now())
	}
	if oe, ok := errors.AsType[*oidc.Error](err); ok && oe.ErrorType == oidc.InvalidGrant {
		return true, c.revoke(ctx, l)
	}
	unreachable(l, err)
	return false, identity.ErrNoAnswer
}

// unreachable logs why the IdP of l gave no answer (never a token).
func unreachable(l Link, err error) {
	slog.Default().Warn("idp recheck: identity provider unreachable", "idp_id", l.IdPID, "err", err)
}

// revoke ends the sessions of l's user, then drops the refused token with
// the audit; a failure after the first step is retried once l is stale again,
// with the token that is still there. When the database is too busy for the
// first step (identity.ErrNotSignedOut), the caller releases l.
func (c *checker) revoke(ctx context.Context, l Link) error {
	if err := c.svc.RevokeUserSessions(ctx, l.OrgID, l.UserID, "idp"); err != nil {
		return err
	}
	return c.store.RevokeLink(ctx, l)
}

// release makes l stale, with the token that is still there: the next run or renewal
// asks about it, before every link that is stale by its age.
func (c *checker) release(ctx context.Context, l Link) error {
	return c.store.UpdateLink(ctx, l, nil, time.Unix(0, 0))
}

// party is the relying party of IdP id, discovered on first use. An IdP deleted
// meanwhile, and its links with it, is down.
func (c *checker) party(ctx context.Context, id uuid.UUID) party {
	if known, ok := c.parties.Load(id); ok {
		return known.(party)
	}
	var p party
	idp, err := c.store.Get(ctx, id)
	switch {
	case err == nil:
		p.rp, _, p.down = relyingParty(ctx, c.cfg, idp)
	case errors.Is(err, errNotFound):
		p.down = err
	default:
		return party{err: err} // the next link tries again
	}
	c.parties.Store(id, p)
	return p
}

// optional is nil for "": the IdP issued no new refresh token, keep the stored one.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// RecheckArgs is the idp.recheck job; it carries nothing.
type RecheckArgs struct{}

// Kind implements river.JobArgs.
func (RecheckArgs) Kind() string { return "idp.recheck" }

// InsertOpts runs the job in the idp queue.
func (RecheckArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueIdP} }

type recheckWorker struct {
	river.WorkerDefaults[RecheckArgs]
	store IdPStore
	svc   *identity.Service
	cfg   Config
}

// recheckTimeout bounds one idp.recheck run (River's default is 1 min). Shortly
// before its end no new link is asked for, and the next run goes on with those
// that are left. It stays under RecheckInterval, so runs do not pile up.
const recheckTimeout = 5 * time.Minute

// Timeout implements river.Worker.
func (*recheckWorker) Timeout(*river.Job[RecheckArgs]) time.Duration { return recheckTimeout }

// Work rechecks the OIDC links and beside them the links of the auth connectors:
// neither takes the time of the other, and an error of one does not stop the other.
func (w *recheckWorker) Work(ctx context.Context, _ *river.Job[RecheckArgs]) error {
	var oidcErr, connErr error
	var wg sync.WaitGroup
	wg.Go(func() { oidcErr = Recheck(ctx, w.store, w.svc, w.cfg) })
	wg.Go(func() { connErr = w.svc.RecheckConnectors(ctx, RecheckAfter, RecheckBatch) })
	wg.Wait()
	return errors.Join(oidcErr, connErr)
}

// RegisterJobs adds the idp.recheck worker and returns its periodic job
// (every RecheckInterval, run by the River leader) for jobs.NewClient.
func RegisterJobs(workers *river.Workers, store IdPStore, s *identity.Service, cfg Config) []*river.PeriodicJob {
	river.AddWorker(workers, &recheckWorker{store: store, svc: s, cfg: cfg})
	return []*river.PeriodicJob{
		river.NewPeriodicJob(river.PeriodicInterval(RecheckInterval),
			func() (river.JobArgs, *river.InsertOpts) { return RecheckArgs{}, nil },
			&river.PeriodicJobOpts{ID: "idp.recheck"}),
	}
}
