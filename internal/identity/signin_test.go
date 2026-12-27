package identity

import (
	"context"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// signInWay is a way of user to a session in org. call can be made again after a refusal, with
// the same code or token.
type signInWay struct {
	svc       *Service
	pool      *pgxpool.Pool
	user, org uuid.UUID
	call      func() error
}

func (s signInStand) way(call func() error) signInWay {
	return signInWay{svc: s.svc, pool: s.pool, user: s.bob, org: s.org, call: call}
}

// signInWays are the ways to a browser session, those with a handler of this package through it.
var signInWays = map[string]func(*testing.T) signInWay{
	"password": func(t *testing.T) signInWay {
		s := newSignInStand(t, principal.RoleMember, false, false)
		return s.way(passwordCall(newAuthClient(t, s.svc)))
	},
	"second factor": func(t *testing.T) signInWay {
		s := newSignInStand(t, principal.RoleMember, false, true)
		res, err := s.login()
		require.NoError(t, err)
		client, code := newAuthClient(t, s.svc), codeAt(t, s.totp, currentStep())
		return s.way(func() error {
			_, err := client.CompleteMFA(context.Background(), connect.NewRequest(&werbotv1.CompleteMFARequest{
				MfaToken: res.MFAToken, Proof: &werbotv1.CompleteMFARequest_TotpCode{TotpCode: code}}))
			return err
		})
	},
	"provider": func(t *testing.T) signInWay {
		s := newSignInStand(t, principal.RoleMember, false, false)
		ref, in := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Second", true)), externalIn("sub-bob", "bob@example.com")
		_, err := extLogin(t, s.svc, ref, in)
		require.NoError(t, err, "bob is linked")
		return s.way(func() error { _, err := s.svc.ExternalLogin(context.Background(), ref, in, "test"); return err })
	},
	"first sign-in through a provider": func(t *testing.T) signInWay {
		s := newSignInStand(t, principal.RoleMember, false, false)
		ref := linkRef(s.pool, s.org, seedProvider(t, s.pool, s.org, "Second", true))
		return s.way(func() error {
			_, err := s.svc.ExternalLogin(context.Background(), ref, externalIn("sub-bob", "bob@example.com"), "test")
			return err
		})
	},
	"provider form": func(t *testing.T) signInWay {
		id := uuid.New()
		svc, client, org := newConnectorService(t, func(org uuid.UUID) sdk.AuthConnector { return directory(org, id) })
		return signInWay{svc: svc, pool: sysOf(t, svc), user: userID(t, svc, "alice"), org: org, call: func() error {
			_, err := loginExternal(client, id, "alice", testPassword)
			return err
		}}
	},
	"switch": func(t *testing.T) signInWay {
		s := newSwitchStand(t, principal.RoleMember, false)
		return s.way(switchCall(t, s.svc, s.token, s.org))
	},
	"switch of support": func(t *testing.T) signInWay {
		s := newSupportStand(t)
		s.grant(t, s.request)
		token := sessionIn(t, s.svc, s.pool, s.staff, s.home)
		s.exec(t, "UPDATE user_session SET mfa_at = now()")
		return signInWay{svc: s.svc, pool: s.pool, user: s.staff, org: s.customer, call: switchCall(t, s.svc, token, s.customer)}
	},
}

func passwordCall(client interface {
	Login(context.Context, *connect.Request[werbotv1.LoginRequest]) (*connect.Response[werbotv1.LoginResponse], error)
}) func() error {
	return func() error {
		_, err := client.Login(context.Background(), connect.NewRequest(&werbotv1.LoginRequest{Email: "bob@example.com", Password: testPassword}))
		return err
	}
}

func switchCall(t *testing.T, svc *Service, token string, org uuid.UUID) func() error {
	t.Helper()
	client := newAuthClient(t, svc)
	return func() error {
		_, err := client.SwitchOrganization(context.Background(), cookieReq(&werbotv1.SwitchOrganizationRequest{OrgId: org.String()}, token))
		return err
	}
}

// held is a transaction that has run a locking statement until free.
func held(t *testing.T, pool *pgxpool.Pool, query string, args ...any) (free func()) {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	free = sync.OnceFunc(func() { _ = tx.Rollback(context.Background()) }) // a timer can call it beside the end of the test
	t.Cleanup(free)
	_, err = tx.Exec(t.Context(), query, args...)
	require.NoError(t, err)
	return free
}

// isFree reports whether nobody has the row that query locks.
func isFree(t *testing.T, pool *pgxpool.Pool, query string, args ...any) bool {
	t.Helper()
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), query+" FOR UPDATE NOWAIT", args...)
		return err
	})
	if err != nil {
		require.True(t, apperr.IsBusy(err), err)
	}
	return err == nil
}

const (
	accountRow = "SELECT FROM users WHERE id = $1"
	memberRow  = "SELECT FROM membership WHERE org_id = $1 AND user_id = $2"
	// removalQueue is where the removal of the right of an instance admin stands (orgstate.QueueRemoval).
	removalQueue = "SELECT pg_advisory_xact_lock(1465079120, hashtext($1::uuid::text))"
)

// TestSignInStandsBehindRemoval: every way in waits behind whoever takes the right of the
// person away, has neither the account nor the membership meanwhile, and gets through after.
func TestSignInStandsBehindRemoval(t *testing.T) {
	for name, prepare := range signInWays {
		t.Run(name, func(t *testing.T) {
			w := prepare(t)
			before := sessionsOf(t, w.pool, w.user)
			free := held(t, w.pool, removalQueue, w.user)
			done := make(chan error, 1)
			go func() { done <- w.call() }()
			login := dbtest.LoginPool(t, w.pool)
			require.Eventually(t, func() bool {
				return count(t, login, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event = 'advisory'`) == 1
			}, 5*time.Second, 5*time.Millisecond, "the sign-in waits in the queue")
			assert.True(t, isFree(t, w.pool, accountRow, w.user), "the account")
			assert.True(t, isFree(t, w.pool, memberRow, w.org, w.user), "the membership")
			assert.Equal(t, before, sessionsOf(t, w.pool, w.user))
			free()
			require.NoError(t, <-done)
		})
	}
}

// TestSignInLeavesAccount: while an organization holds the membership, no way in has the
// account for longer than half a second at a time, and it ends as busy with nothing done.
// The same code or token gets through later.
func TestSignInLeavesAccount(t *testing.T) {
	for name, prepare := range signInWays {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := prepare(t)
			b := dbtest.NewTenant(t, w.pool, "b")
			rows := dbtest.Rows(t, w.pool, b.ID)
			sessions, audits := sessionsOf(t, w.pool, w.user), loginAudits(t, w.pool)
			free := held(t, w.pool, memberRow+" FOR UPDATE", w.org, w.user)
			begin, done := time.Now(), make(chan error, 1)
			go func() { done <- w.call() }()
			var longest time.Duration
			var err error
			for taken, over := time.Now(), false; !over; time.Sleep(5 * time.Millisecond) {
				select {
				case err = <-done:
					over = true
				default:
				}
				if isFree(t, w.pool, accountRow, w.user) {
					taken = time.Now()
				}
				longest = max(longest, time.Since(taken))
				require.Less(t, time.Since(begin), 6*time.Second, "the sign-in still waits")
			}
			assert.Greater(t, longest, 300*time.Millisecond, "control: it had the account")
			assert.Less(t, longest, time.Second)
			assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(apperr.ToConnect(err)))
			require.ErrorContains(t, err, "busy, try again later")
			assert.Equal(t, sessions, sessionsOf(t, w.pool, w.user))
			assert.Equal(t, audits, loginAudits(t, w.pool))
			free()
			require.NoError(t, w.call(), "the same call later")
			assert.Equal(t, audits+1, loginAudits(t, w.pool))
			assert.Equal(t, rows, dbtest.Rows(t, w.pool, b.ID))
		})
	}
}
