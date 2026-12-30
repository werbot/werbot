package identity

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// slowSessions makes each new session take d inside its transaction.
func slowSessions(t *testing.T, pool *pgxpool.Pool, d string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, pool).Exec(t.Context(), `CREATE FUNCTION slow_session() RETURNS trigger LANGUAGE plpgsql AS
		'BEGIN PERFORM pg_sleep(`+d+`); RETURN NEW; END';
		CREATE TRIGGER slow_session BEFORE INSERT ON user_session FOR EACH ROW EXECUTE FUNCTION slow_session()`)
	require.NoError(t, err)
}

// endless keeps n calls of call going until the test ends; ended receives the result of each.
func endless(t *testing.T, n int, call func() error, ended func(error)) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { stop(); wg.Wait() })
	for i := range n {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * 50 * time.Millisecond)
			for ctx.Err() == nil {
				ended(call())
			}
		})
	}
}

// TestRemovalBesideEndlessSignIns: sign-ins of an instance admin that overlap without end do
// not hold up the removal of the right, and they get through too.
func TestRemovalBesideEndlessSignIns(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	olga := userID(t, s.svc, "olga")
	setInstanceAdmin(t, s.pool, olga, true)
	setInstanceAdmin(t, s.pool, s.bob, true)
	slowSessions(t, s.pool, "0.3")
	was := credentials{Email: "bob@example.com", PasswordHash: testPasswordHash()} // argon2 would leave gaps
	endless(t, 8, func() error { _, err := s.svc.finishLogin(context.Background(), s.bob, s.org, was, "test"); return err },
		func(err error) { assert.NoError(t, err) })
	require.Eventually(t, func() bool { return sessionsOf(t, s.pool, s.bob) > 0 }, 5*time.Second, 10*time.Millisecond)

	begin := time.Now()
	require.NoError(t, dbx.Again(t.Context(), apperr.ErrUnavailable, func(ctx context.Context, fn func(pgx.Tx) error) error {
		return dbx.System(ctx, s.svc.pool, dbx.ReasonInstance, fn)
	}, func(ctx context.Context, tx pgx.Tx) error {
		_, err := s.svc.RemoveInstanceAdmin(ctx, tx, olga, s.bob)
		return err
	}))
	assert.Less(t, time.Since(begin), 3*time.Second)
	assert.Zero(t, count(t, s.pool, "SELECT count(*) FROM users WHERE id = $1 AND instance_admin", s.bob))
}

// TestSignInTriesAgain: a sign-in that others hold up for a moment gets through by itself.
func TestSignInTriesAgain(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	free := held(t, s.pool, memberRow+" FOR UPDATE", s.org, s.bob)
	time.AfterFunc(700*time.Millisecond, free)
	begin := time.Now()
	_, err := s.login()
	require.NoError(t, err)
	assert.Greater(t, time.Since(begin), 700*time.Millisecond, "control: it waited longer than one try does")
}

// TestNewPersonWaitsLonger: nobody waits for the sign-in of a person without an account, so
// it waits for the organization longer than one of a member does: many new people come at once.
func TestNewPersonWaitsLonger(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	ref := signupRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Second", true))
	free := held(t, s.pool, "SELECT FROM organization WHERE id = $1 FOR UPDATE", s.org)
	time.AfterFunc(2600*time.Millisecond, free) // three tries of a member are over
	_, err := extLogin(t, s.svc, ref, externalIn("sub-eve", "eve@example.com"))
	require.NoError(t, err)
	assert.Equal(t, 1, sessionsOf(t, s.pool, userID(t, s.svc, "eve")))
}

// TestSignInLeavesQueue: while somebody has the account, a sign-in stands in the queue for
// two seconds at a time, less than the removal of the right waits there (adminWait).
func TestSignInLeavesQueue(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	held(t, s.pool, accountRow+" FOR UPDATE", s.bob)
	done := make(chan error, 1)
	go func() { _, err := s.login(); done <- err }()
	endsOrWaits(t, s.pool, done)
	begin := time.Now()
	held(t, s.pool, removalQueue, s.bob)
	assert.Less(t, time.Since(begin), 2300*time.Millisecond)
	assert.Greater(t, time.Since(begin), time.Second, "control: the sign-in stood there")
	require.ErrorIs(t, <-done, apperr.ErrUnavailable)
}

// TestBusySecondFactorCostsNoAttempt: an attempt that ends as busy is given back, one with a
// wrong code is not.
func TestBusySecondFactorCostsNoAttempt(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, true)
	dbtest.OneRateWindow(t, s.pool)
	res, err := s.login()
	require.NoError(t, err)
	step := currentStep()
	complete := func(code string) error {
		_, err := s.svc.CompleteMFA(context.Background(), res.MFAToken, MFAProof{TOTP: code}, "test")
		return err
	}
	for range MFAAttempts - 1 {
		require.ErrorIs(t, complete(wrongCode(t, s.totp, step)), ErrInvalidCode)
	}
	free := held(t, s.pool, memberRow+" FOR UPDATE", s.org, s.bob)
	require.ErrorIs(t, complete(codeAt(t, s.totp, step)), apperr.ErrUnavailable)
	free()
	require.NoError(t, complete(codeAt(t, s.totp, step)), "the last attempt is still there")
	res, err = s.login()
	require.NoError(t, err)
	require.ErrorIs(t, complete(codeAt(t, s.totp, step+1)), apperr.ErrResourceExhausted, "control: it was the last one")
}

// TestBusyPasskeyGivesNothingBack: a passkey is not counted, so a busy one gives back no
// attempt with a code.
func TestBusyPasskeyGivesNothingBack(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	dbtest.OneRateWindow(t, s.pool)
	ctx, who := t.Context(), dbq.GetMFALoginTokenRow{UserID: s.bob, OrgID: s.org}
	attempt := func() error { return s.svc.limit(ctx, "mfa:"+s.bob.String(), MFAAttempts, MFAWindow) }
	for range MFAAttempts {
		require.NoError(t, attempt())
	}
	require.ErrorIs(t, s.svc.mfaRefused(ctx, who, factorTOTP, orgstate.ErrSignInBusy), orgstate.ErrSignInBusy)
	require.NoError(t, attempt(), "control: a code is given back")
	require.ErrorIs(t, s.svc.mfaRefused(ctx, who, factorWebAuthn, orgstate.ErrSignInBusy), orgstate.ErrSignInBusy)
	require.ErrorIs(t, attempt(), apperr.ErrResourceExhausted)
}

// TestProviderSignInRateLimit: past ExternalPerUser sign-ins of a person through the
// providers of one organization in a minute the next one is refused. Another person, and the
// same one in another organization, have a count of their own.
func TestProviderSignInRateLimit(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false)
	dbtest.OneRateWindow(t, s.pool)
	other := seedOrg(t, s.pool, "Other")
	join(t, s.pool, other, s.bob, principal.RoleMember)
	seedUser(t, s.pool, s.org, "carol", principal.RoleMember)
	ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Second", true))
	bob := externalIn("sub-bob", "bob@example.com")
	for i := range ExternalPerUser { // the first one links him
		_, err := extLogin(t, s.svc, ref, bob)
		require.NoError(t, err, "sign-in %d", i+1)
	}
	sessions := sessionsOf(t, s.pool, s.bob)
	_, err := extLogin(t, s.svc, ref, bob)
	require.ErrorIs(t, err, apperr.ErrResourceExhausted)
	assert.Equal(t, sessions, sessionsOf(t, s.pool, s.bob))
	_, err = extLogin(t, s.svc, ref, externalIn("sub-carol", "carol@example.com"))
	require.NoError(t, err, "another person")
	_, err = extLogin(t, s.svc, linkRef(s.pool, other, seedProvider(t, s.pool, other, "Corp", true)), bob)
	require.NoError(t, err, "another organization")
	_, err = s.login()
	require.NoError(t, err, "the password")
}

// TestOtherOrganizationDelaysSignIn: an organization that holds the membership of a person
// and sends sign-ins of that person through its provider all the time does not keep them out
// of another organization.
func TestOtherOrganizationDelaysSignIn(t *testing.T) {
	s := newSignInStand(t, principal.RoleMember, false, false) // bob's password opens Acme
	other := seedOrg(t, s.pool, "Other")
	join(t, s.pool, other, s.bob, principal.RoleMember)
	ref := linkRef(s.pool, other, seedProvider(t, s.pool, other, "Corp", true))
	in := externalIn("sub-bob", "bob@example.com")
	_, err := extLogin(t, s.svc, ref, in)
	require.NoError(t, err)
	held(t, s.pool, memberRow+" FOR UPDATE", other, s.bob)
	endless(t, 25, func() error { _, err := s.svc.ExternalLogin(context.Background(), ref, in, "test"); return err },
		func(err error) { assert.Error(t, err); time.Sleep(20 * time.Millisecond) })
	require.Eventually(t, func() bool { return !isFree(t, s.pool, accountRow, s.bob) }, 5*time.Second, time.Millisecond)
	time.Sleep(500 * time.Millisecond) // all of them wait
	for range 5 {
		begin := time.Now()
		_, err := s.login()
		require.NoError(t, err)
		assert.Less(t, time.Since(begin), 2*time.Second)
		t.Logf("a sign-in took %v", time.Since(begin).Round(time.Millisecond))
	}
}
