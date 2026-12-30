package identity

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// signIn is orgstate.SignIn as the system. What fn returns through variables of its caller it
// sets anew in each try.
func (s *Service) signIn(ctx context.Context, userID uuid.UUID, lock orgstate.AccountLock, fn func(context.Context, pgx.Tx) error) error {
	return orgstate.SignIn(ctx, func(ctx context.Context, fn func(pgx.Tx) error) error {
		return dbx.System(ctx, s.pool, dbx.ReasonLogin, fn)
	}, userID, lock, fn)
}

// signInExternal is signIn of who through a provider of orgID, one at a time for each person
// and organization on this server, and the next one waits without a connection. So the
// sign-ins that an organization sends hold the account, for which a sign-in to another
// organization waits, once and not once for each of them.
func (s *Service) signInExternal(ctx context.Context, orgID, who uuid.UUID, fn func(context.Context, pgx.Tx) error) error {
	return orgstate.SignIn(ctx, func(ctx context.Context, fn func(pgx.Tx) error) error {
		begin := func() error { return dbx.System(ctx, s.pool, dbx.ReasonLogin, fn) }
		if who == uuid.Nil {
			return begin()
		}
		return s.externals.Do(ctx, []uuid.UUID{uuid.NewSHA1(orgID, who[:])}, begin)
	}, who, orgstate.ChangeAccount, fn)
}

// admitExternal returns whose sign-in through ref it is, before it locks anything, and counts
// it: linked, else the member with the verified email of id, else uuid.Nil, a new person or
// nobody. The sign-in finds the person again under the lock (externalUser).
func (s *Service) admitExternal(ctx context.Context, ref IdPRef, linked uuid.UUID, id ExternalIdentity) (uuid.UUID, error) {
	who := linked
	if who == uuid.Nil && id.EmailVerified {
		err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
			who, err = newStore(tx).FindMemberByEmail(ctx, dbq.FindMemberByEmailParams{OrgID: ref.OrgID, Email: normalizeEmail(id.Email)})
			return err
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, err
		}
	}
	if who == uuid.Nil {
		return who, nil
	}
	return who, s.limit(ctx, "external:"+ref.OrgID.String()+":"+who.String(), ExternalPerUser, time.Minute)
}

// LoginPage is where a failed sign-in through a redirect provider ends: failed, or the page
// that says that the server is busy, as the person can try again at once, or that the
// organization has to verify the domain of the email or invite the person.
func LoginPage(failed string, err error) string {
	switch {
	case errors.Is(err, orgstate.ErrSignInBusy):
		return "/login?error=busy"
	case errors.Is(err, ErrDomainNotVerified):
		return "/login?error=domain"
	}
	return failed
}
