package identity

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/domainname"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// ErrNoOwnerSignIn refuses to take away the last way in which an active owner signs in to
// an organization.
var ErrNoOwnerSignIn = fmt.Errorf("no active owner could sign in after this: an owner needs a password or an enabled identity provider: %w", apperr.ErrFailedPrecondition)

// planQuestions is how many plans learnPlans asks for at once.
const planQuestions = 16

// lostSignIn is what a change takes away: an owner, an identity provider, or the features
// of an organization, with the providers of the connectors that need them.
type lostSignIn struct {
	user, idp uuid.UUID
	features  []sdk.Feature
}

// WithdrawProvider runs fn, which disables or deletes the identity provider idpID of orgID,
// in a transaction of orgID that holds its owners. It is ErrNoOwnerSignIn, and fn does not
// run, when no active owner could sign in without the provider. A change of the owners
// waits for it, or it waits and sees that change. fn locks the provider after the owners,
// as a login does.
func (s *Service) WithdrawProvider(ctx context.Context, orgID, idpID uuid.UUID, fn func(pgx.Tx) error) error {
	if err := s.learnPlans(ctx, orgID, uuid.Nil); err != nil {
		return err
	}
	p, _ := principal.From(ctx)
	return s.changeMembers(ctx, orgID, p.UserID, func(tx pgx.Tx) error {
		if _, err := lockOwners(ctx, newStore(tx), orgID, uuid.Nil); err != nil {
			return err
		}
		if err := s.keepSignInOf(ctx, tx, orgID, lostSignIn{idp: idpID}); err != nil {
			return err
		}
		return fn(tx)
	})
}

// KeepsOwnerSignIn is ErrNoOwnerSignIn when an active owner of orgID can sign in now and
// none could without the features lost of the plan. It holds the owners until tx, which
// runs as werbot_system, ends, so tx has nothing locked before but the installation: the
// queues and the owners are steps 5 and 6 of queue.go. LearnOwnerPlans comes before tx.
func (s *Service) KeepsOwnerSignIn(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost []sdk.Feature) error {
	if _, err := lockOwners(ctx, newStore(tx), orgID, uuid.Nil); err != nil {
		return err
	}
	return s.keepOwnerSignIn(ctx, tx, orgID, lostSignIn{features: lost})
}

// LearnOwnerPlans is learnPlans before KeepsOwnerSignIn of orgID.
func (s *Service) LearnOwnerPlans(ctx context.Context, orgID uuid.UUID) error {
	return s.learnPlans(ctx, orgID, uuid.Nil)
}

// keepSignInOf is keepOwnerSignIn in a transaction of orgID.
func (s *Service) keepSignInOf(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost lostSignIn) error {
	return dbx.AsSystem(ctx, tx, dbx.ReasonLogin, func() error { return s.keepOwnerSignIn(ctx, tx, orgID, lost) })
}

// keepOwnerSignIn is ErrNoOwnerSignIn when an active owner of orgID can sign in now and
// none could without lost. Where nobody can already, nothing more is lost. tx runs as
// werbot_system and holds the owners (lockOwners).
func (s *Service) keepOwnerSignIn(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost lostSignIn) error {
	if remains, err := s.ownerSignsIn(ctx, tx, orgID, lost); err != nil || remains {
		return err
	}
	now, err := s.ownerSignsIn(ctx, tx, orgID, lostSignIn{})
	if err == nil && now {
		err = ErrNoOwnerSignIn
	}
	return err
}

// ownerSignsIn is orgstate.OwnerSignsIn without lost, with the plans of learnPlans: under
// the locks of tx their source is not asked. A provider whose plan is not known counts, as
// it does at a sign-in.
func (s *Service) ownerSignsIn(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost lostSignIn) (bool, error) {
	return orgstate.OwnerSignsIn(limits.KnownOnly(ctx), tx, orgID, lost.user, func(ctx context.Context, tx pgx.Tx, of uuid.UUID, emails []string) (bool, error) {
		without := lost
		if of != orgID { // another organization of an owner keeps its features
			without.features = nil
		}
		return s.hasProvider(ctx, tx, of, without, emails)
	})
}

// learnPlans asks for the plans on which the answer of ownerSignsIn depends. Call it before
// the first lock, for the source may take 2 s. They are the plans of orgID (uuid.Nil: of
// every organization) if userID (uuid.Nil: somebody) owns it, and of the other organizations
// through which its owners may sign in. Without a source of plans it takes no connection.
func (s *Service) learnPlans(ctx context.Context, orgID, userID uuid.UUID) error {
	if !s.cfg.PlanLimits.HasSource() {
		return nil
	}
	var orgs []uuid.UUID
	if err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		orgs, err = newStore(tx).ListSignInOrgs(ctx, dbq.ListSignInOrgsParams{OrgID: orgID, UserID: userID})
		return err
	}); err != nil {
		return fmt.Errorf("list the organizations that sign the owners in: %w", err)
	}
	var g errgroup.Group
	g.SetLimit(planQuestions)
	for _, id := range orgs {
		g.Go(func() error { s.cfg.PlanLimits.For(ctx, id); return nil })
	}
	return g.Wait()
}

// LearnAccountPlans is learnPlans before DeleteUser of the account with email, if there is one.
func (s *Service) LearnAccountPlans(ctx context.Context, email string) error {
	if !s.cfg.PlanLimits.HasSource() {
		return nil
	}
	var userID uuid.UUID
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		userID, err = newStore(tx).UserIDByEmail(ctx, normalizeEmail(email))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.learnPlans(ctx, uuid.Nil, userID)
}

// hasProvider reports whether orgID has an enabled identity provider, without what is lost,
// that its plan has and that the login page offers to one of emails. All is read in tx:
// whoever asks holds locks, for which others may wait with the last connections of the
// pool. A connector that cannot answer is an error.
func (s *Service) hasProvider(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lost lostSignIn, emails []string) (bool, error) {
	st := newStore(tx)
	rows, err := st.ListOrgIdPs(ctx, orgID)
	if err != nil {
		return false, fmt.Errorf("list identity providers: %w", err)
	}
	if slices.ContainsFunc(rows, func(r dbq.ListOrgIdPsRow) bool { return r.ID != lost.idp }) {
		return true, nil
	}
	for _, c := range s.cfg.Connectors.All() {
		if slices.Contains(lost.features, c.Feature()) {
			continue
		}
		l, ok := c.(sdk.ProviderLister)
		if !ok {
			return false, fmt.Errorf("auth connector %q does not tell its providers: %w", c.Kind(), sdk.ErrNotSupported)
		}
		infos, err := l.ListProviders(ctx, tx, orgID)
		if err != nil {
			return false, fmt.Errorf("list %s identity providers: %w", c.Kind(), err)
		}
		infos = slices.DeleteFunc(slices.Clone(infos), func(i sdk.IdPInfo) bool { return i.ID == lost.idp })
		if ok, err := offered(ctx, st, orgID, infos, emails); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// offered reports whether somebody with one of emails gets to one of infos, providers of
// orgID. A provider that redirects has a direct link; a form is only where StartLogin shows
// it: the organization of the email (GetLoginOrg) is orgID.
func offered(ctx context.Context, st *dbq.Queries, orgID uuid.UUID, infos []sdk.IdPInfo, emails []string) (bool, error) {
	if len(infos) == 0 || slices.ContainsFunc(infos, func(i sdk.IdPInfo) bool { return !i.Password }) {
		return len(infos) > 0, nil
	}
	for _, email := range emails {
		org, err := st.GetLoginOrg(ctx, domainname.OfEmail(email))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, fmt.Errorf("look for the organization of an email: %w", err)
		}
		if err == nil && org.OrgID == orgID {
			return true, nil
		}
	}
	return false, nil
}

// ensureOwnerMayGo is ensureNotLastOwner that also keeps an owner who can sign in to orgID:
// ErrNoOwnerSignIn. tx is one of orgID; learnPlans comes before it. Ask it for owners only:
// a connector that cannot answer refuses.
func (s *Service) ensureOwnerMayGo(ctx context.Context, tx pgx.Tx, orgID, userID uuid.UUID) error {
	if err := ensureNotLastOwner(ctx, newStore(tx), orgID, userID); err != nil {
		return err
	}
	return s.keepSignInOf(ctx, tx, orgID, lostSignIn{user: userID})
}

// ensureAccountMayGo is ensureDeletable that also keeps an owner who can sign in in every
// organization of userID: ErrNoOwnerSignIn. tx runs as werbot_system; learnPlans comes
// before it.
func (s *Service) ensureAccountMayGo(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	if err := ensureDeletable(ctx, tx, userID); err != nil {
		return err
	}
	memberships, err := newStore(tx).LockUserMemberships(ctx, userID)
	if err != nil {
		return err
	}
	for _, m := range memberships {
		if m.Owner {
			if err := s.keepOwnerSignIn(ctx, tx, m.OrgID, lostSignIn{user: userID}); err != nil {
				return err
			}
		}
	}
	return nil
}
