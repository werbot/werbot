package supportaccess

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk/recordings"
)

const wholeAccount = "account deleted"

// crowd is staff with access to two organizations, a and c, whom two servers serve.
type crowd struct {
	*stand
	other    *Service // the second server
	c        uuid.UUID
	inA, inC Request
	token    string // of a password reset
	purger   *orglife.Purger
}

// errBusy: a transaction of disable has given up all its tries.
var errBusy = errors.New("busy in every try")

// disable is POST /Users of the directory of org with active false, in the two steps of the
// module: it closes the access without the account, and then provisions staff by the email,
// which keeps the account locked where staff is a regular member and is refused elsewhere, and
// ends the rest in the same transaction. That one gives up a wait after half a second, and when
// it has given up all its tries the directory sends the request again.
func (c *crowd) disable(ctx context.Context, org uuid.UUID, email string) error {
	begin := func(ctx context.Context, fn func(pgx.Tx) error) error {
		return dbx.System(ctx, c.pool, dbx.ReasonSupport, fn)
	}
	err := dbx.Again(ctx, errBusy, begin, func(ctx context.Context, tx pgx.Tx) error {
		return c.ids.CloseAccess(ctx, tx, org, c.staff, identity.ReasonSCIM, "scim:1")
	})
	for again := err == nil; again; again = errors.Is(err, errBusy) {
		err = dbx.Again(ctx, errBusy, begin, func(ctx context.Context, tx pgx.Tx) error {
			if err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
				_, _, err := c.ids.Provision(ctx, sp, org, identity.ProvisionInput{Email: email})
				return err
			}); err != nil && strings.Contains(err.Error(), "SQLSTATE") {
				return err
			}
			return c.ids.Deprovision(ctx, tx, org, c.staff, identity.ReasonSCIM, "scim:1")
		})
	}
	return err
}

// everything is a flood of session starts by staff and by an agent of it, of switches
// from home and back, of commands that need an approval and are denied, and of bindings for
// staff, in org. One worker asks and two switch: each of these calls shares the row of the
// organization or of the account, and several without a gap would hold up its deletion.
func (c *crowd) everything(t *testing.T, org uuid.UUID, servers ...*pgxpool.Pool) (stop func()) {
	t.Helper()
	w := c.newStarter(t, org, servers...)
	boss := owner(org, one[uuid.UUID](t, c.stand, "SELECT user_id FROM membership WHERE org_id = $1 AND role = 'owner' AND disabled_at IS NULL LIMIT 1", org))
	asks := func(ctx context.Context, n int) error {
		id, err := w.asked(ctx, n)
		if err != nil {
			return err
		}
		if _, err := w.access[0].Decide(ctx, boss, id, false, ""); err != nil {
			return err
		}
		_, err = w.access[0].Create(principal.With(ctx, boss), org, access.CreateInput{SubjectType: "user", SubjectID: c.staff, ResourceID: &w.start.ResourceID})
		return err
	}
	switches := func(from, to uuid.UUID) starting {
		return func(ctx context.Context, _ int) error {
			p, err := c.signedIn(ctx, from)
			if err != nil { // staff is no member there any more
				return apperr.ErrUnauthenticated
			}
			_, err = c.ids.SwitchOrganization(principal.With(ctx, p), to, "test")
			return err
		}
	}
	w.call = func(worker int) starting {
		switch {
		case worker == 0:
			return asks
		case worker == 2:
			return switches(c.home, org)
		case worker == 6:
			return switches(org, c.home)
		case worker%4 == 1:
			return w.byAgent
		}
		return w.one
	}
	return w.flood(t)
}

// closers are all ways in which an access of staff ends.
func (c *crowd) closers(t *testing.T, email string) map[string]func(ctx context.Context) error {
	t.Helper()
	olaf := c.olaf(t)
	deprovision := func(org uuid.UUID) func(context.Context) error {
		return func(ctx context.Context) error { return c.disable(ctx, org, email) }
	}
	revoke := func(svc *Service, r Request, by uuid.UUID) func(context.Context) error {
		return func(ctx context.Context) error {
			_, err := svc.Revoke(ctx, owner(r.OrgID, by), r.ID)
			return err
		}
	}
	over := func(ctx context.Context) error { // the time of the access to c
		_, err := c.sys.Exec(ctx, "UPDATE support_access_request SET expires_at = now() WHERE id = $1 AND status = 'active'", c.inC.ID)
		return err
	}
	return map[string]func(context.Context) error{
		"revoke":           revoke(c.svc, c.inA, c.a.Owner),
		"revoke elsewhere": revoke(c.other, c.inC, one[uuid.UUID](t, c.stand, "SELECT user_id FROM membership WHERE org_id = $1 AND role = 'owner'", c.c)),
		"end": func(ctx context.Context) error {
			_, err := c.other.End(ctx, principal.Principal{UserID: c.staff}, c.inA.ID)
			return err
		},
		"job": func(ctx context.Context) error {
			if err := over(ctx); err != nil {
				return err
			}
			return c.svc.Expire(ctx)
		},
		"job of the other server":  c.other.Expire,
		"disabled by the customer": deprovision(c.a.ID),
		"disabled at home":         deprovision(c.home),
		"signed out by the customer": func(ctx context.Context) error { // again and again
			for range 5 {
				if err := c.system(func(tx pgx.Tx) error { return c.ids.RevokeSessions(ctx, tx, c.a.ID, c.staff, identity.ReasonIdP) }); err != nil {
					return err
				}
			}
			return nil
		},
		"signed out at home": func(ctx context.Context) error {
			return c.system(func(tx pgx.Tx) error { return c.ids.RevokeSessions(ctx, tx, c.home, c.staff, identity.ReasonIdP) })
		},
		"removed at home": func(ctx context.Context) error {
			return c.ids.RemoveMember(principal.With(ctx, principal.Principal{UserID: olaf.UserID, OrgID: c.home, Role: principal.RoleOwner}), c.staff)
		},
		"no admin any more": func(ctx context.Context) error {
			_, err := c.sys.Exec(ctx, "UPDATE users SET instance_admin = false WHERE id = $1", c.staff)
			return err
		},
		"password reset": func(ctx context.Context) error { return c.ids.ResetPassword(ctx, c.token, "new correct horse") },
		"organization deleted": func(ctx context.Context) error {
			if _, err := c.lifecycle(c.ids.RevokeOrgSessions).DeleteByAdmin(ctx, olaf, c.c); err != nil {
				return err
			}
			if _, err := c.sys.Exec(ctx, "UPDATE organization SET purge_after = now() WHERE id = $1", c.c); err != nil {
				return err
			}
			_, err := c.purger.Run(context.WithoutCancel(ctx)) // it begins nothing with little time left
			return err
		},
		wholeAccount: func(ctx context.Context) (err error) { // the starts hold it up, so it tries until they stop
			for again := true; again && ctx.Err() == nil; time.Sleep(100 * time.Millisecond) {
				err = dbx.System(ctx, c.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
					if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '500ms'"); err != nil {
						return err
					}
					_, err := c.ids.DeleteUser(ctx, tx, email)
					return err
				})
				again = err != nil && strings.Contains(err.Error(), "57014")
			}
			return err
		},
		"asks again": func(ctx context.Context) error { // closes a request whose time is over
			if err := over(ctx); err != nil {
				return err
			}
			return dbx.System(ctx, c.pool, dbx.ReasonSupport, func(tx pgx.Tx) error {
				_, err := c.svc.Create(ctx, tx, NewRequest{OrgID: c.c, RequestedBy: c.staff, Reason: reason, Role: principal.RoleMember, Duration: time.Hour})
				return err
			})
		},
	}
}

// TestEndsMeetStartsWithoutDeadlock: every way in which an access ends meets the others
// and the session starts of the person, who has access to two organizations, on two
// servers. Each may refuse, as another one was first; none is the victim of a deadlock
// or waits for a lock until the end.
func TestEndsMeetStartsWithoutDeadlock(t *testing.T) {
	base := newLossStand(t)
	first, second := base.server(t, 24), base.server(t, 24)
	cfg := base.svc.cfg
	cfg.Pool = first
	base.svc = New(cfg)
	cfg.Pool = second
	other := New(cfg)
	keys, err := orgkey.New(t.Context(), base.pool, base.box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	purger := orglife.NewPurger(first, orglife.NewStores(keys, recstore.NewFS(t.TempDir()), "disk", http.DefaultClient, nil), orglife.PurgeDeps{
		Holds:          func(context.Context) ([]recordings.Window, error) { return nil, nil },
		Hooks:          func() iter.Seq2[string, orglife.PurgeHook] { return func(func(string, orglife.PurgeHook) bool) {} },
		DeleteAccounts: base.ids.DeleteOrphanedAccounts,
	}, slog.New(slog.DiscardHandler))
	const rounds, others = 14, 3 // others: the organizations a, b and home
	for round := range rounds {
		s := *base
		s.staff = s.newStaff(t, "Kim")
		c := &crowd{stand: &s, purger: purger, other: other, c: dbtest.Org(t, s.pool)}
		dbtest.User(t, s.pool, c.c, principal.RoleOwner)
		c.inA, c.inC = s.active(t), s.active(t, func(in *NewRequest) { in.OrgID = c.c })
		email := s.emailOf(t, s.staff)
		require.NoError(t, s.ids.RequestPasswordReset(t.Context(), email))
		mails := s.mails(t)
		link := mails[len(mails)-1].Data["url"]
		c.token = link[strings.LastIndex(link, "/")+1:]
		closers := c.closers(t, email)

		stopA := c.everything(t, s.a.ID, first, second)
		stopC := c.everything(t, c.c, first, second)
		names := make([]string, 0, len(closers))
		for name := range closers {
			names = append(names, name)
		}
		rand.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
		if round%2 == 0 { // else all at once
			names = names[:4]
		}
		ctx, cancel := context.WithTimeout(t.Context(), revokeWithin)
		var all, last sync.WaitGroup
		for _, name := range names {
			delay := rand.N(20 * time.Millisecond) //nolint:gosec // only spreads them
			group := &all
			if name == wholeAccount {
				group = &last
			}
			group.Go(func() {
				time.Sleep(delay)
				if err := closers[name](ctx); err != nil {
					assert.NotEqual(t, connect.CodeInternal, connect.CodeOf(apperr.ToConnect(err)), "round %d: %s of %v: %v", round, name, names, err)
				}
				assert.NoError(t, ctx.Err(), "round %d: %s of %v waited until the end", round, name, names)
			})
		}
		all.Wait()
		stopA()
		stopC()
		last.Wait()
		cancel()
		if t.Failed() {
			return
		}
		require.NoError(t, s.svc.Expire(t.Context()))
	}
	assert.Less(t, one[int](t, base, "SELECT count(*) FROM organization"), rounds+others, "control: a purge has run to its end")
	first.Close() // with it the server counts its deadlocks, also those that a purge repeats
	second.Close()
	assert.Zero(t, one[int](t, base, "SELECT deadlocks::int FROM pg_stat_database WHERE datname = current_database()"))
}
