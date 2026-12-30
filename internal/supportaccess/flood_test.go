package supportaccess

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	// floodWorkers is how many calls staff makes at the same time.
	floodWorkers = 32
	// revokeWithin is less than the statement timeout and much more than Revoke needs, also
	// on a busy host: without a limit the calls hold the account without a gap for as long
	// as they go on.
	revokeWithin = 25 * time.Second
)

// flood is what staff does again and again: a call that locks its account or its membership
// for a moment.
type flood struct {
	*stand
	ids    *identity.Service // of another server, with a connection for each worker
	oauth  *oauth.Provider
	second uuid.UUID // another own organization of staff

	access   *access.Service
	resource uuid.UUID // of a, for which its policy lets everybody ask
	request  uuid.UUID // the access that is to end
}

// accessSettings are the settings of a for its access requests.
type accessSettings struct{}

func (accessSettings) AccessSettings(context.Context, uuid.UUID) (access.Settings, error) {
	return access.Settings{GrantDefaultTTL: time.Hour, GrantMaxTTL: time.Hour, RequestPendingTTL: time.Hour}, nil
}

// newFlood also makes each of the calls keep its locks for 50 ms, so that they overlap
// on a slow host as on a fast one.
func newFlood(t *testing.T) *flood {
	t.Helper()
	f := &flood{stand: newStand(t)}
	dbtest.OneRateWindow(t, f.pool)
	_, err := dbtest.OwnerPool(t, f.pool).Exec(t.Context(), `CREATE FUNCTION linger() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN PERFORM pg_sleep(0.05); RETURN NULL; END';
		CREATE TRIGGER linger AFTER INSERT ON audit_event FOR EACH ROW WHEN (NEW.action IN ('auth.login', 'agent.profile.create', 'access.request.create')) EXECUTE FUNCTION linger();
		CREATE TRIGGER linger AFTER UPDATE ON oauth_auth_request FOR EACH ROW EXECUTE FUNCTION linger();
		CREATE TRIGGER linger AFTER UPDATE ON oauth_device_code FOR EACH ROW EXECUTE FUNCTION linger()`)
	require.NoError(t, err)

	cfg := f.pool.Config()
	cfg.MaxConns = floodWorkers
	many, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(many.Close)
	f.ids = identity.New(many, nil, identity.Config{WebURL: "https://w.example.test", Box: f.box})
	require.NoError(t, oauth.EnsureSigningKey(t.Context(), f.pool, f.box))
	keys, err := oauth.LoadKeys(t.Context(), f.pool, f.box, nil)
	require.NoError(t, err)
	f.oauth, err = oauth.New(many, keys, f.ids, nil, oauth.Config{Issuer: "https://w.example.test", WebURL: "https://w.example.test"})
	require.NoError(t, err)

	f.second = dbtest.Org(t, f.pool)
	f.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", f.second, f.staff)

	f.access = access.New(many, &dbtest.Mails{}, accessSettings{}, access.Config{WebURL: "https://w.example.test"})
	f.resource = dbtest.Resource(t, f.sys, f.a.ID, "box", nil)
	dbtest.Fixture{OrgID: f.a.ID}.ApprovalPolicy(t, f.sys, "all", access.ModeManual, `{"resource_ids": ["`+f.resource.String()+`"]}`, `{"all_users": true}`, `{}`)
	return f
}

// insert reads into out what sql returns.
func (f *flood) insert(ctx context.Context, out any, sql string, args ...any) error {
	return f.sys.QueryRow(ctx, sql, args...).Scan(out)
}

// signedIn is a new browser session of staff in org with a fresh second factor.
func (s *stand) signedIn(ctx context.Context, org uuid.UUID) (principal.Principal, error) {
	now := time.Now()
	p := principal.Principal{UserID: s.staff, OrgID: org, Role: principal.RoleOwner, AuthMethod: principal.AuthMethodCookie, MFAAt: &now}
	err := s.sys.QueryRow(ctx, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, mfa_at)
		VALUES (uuid_send(gen_random_uuid()), $1, $2, now() + interval '1 hour', now()) RETURNING id`, s.staff, org).Scan(&p.SessionID)
	return p, err
}

func (f *flood) switches(ctx context.Context) error {
	p, err := f.signedIn(ctx, f.home)
	if err == nil {
		_, err = f.ids.SwitchOrganization(principal.With(ctx, p), f.second, "test")
	}
	return err
}

func (f *flood) approvesDevice(ctx context.Context) error {
	p, err := f.signedIn(ctx, f.home)
	if err != nil {
		return err
	}
	code := make([]byte, 8)
	for i := range code {
		code[i] = op.CharSetBase20[rand.IntN(len(op.CharSetBase20))] //nolint:gosec // only has to be another one each time
	}
	var stored string
	err = f.insert(ctx, &stored, `INSERT INTO oauth_device_code (device_code_hash, user_code, client_id, scopes, expires_at)
		VALUES (uuid_send(gen_random_uuid()), $1, 'werbot-cli', '{openid}', now() + interval '10 minutes') RETURNING user_code`,
		string(code[:4])+"-"+string(code[4:]))
	if err == nil {
		err = f.oauth.ApproveDeviceCode(ctx, p, stored)
	}
	return err
}

func (f *flood) approvesSignIn(ctx context.Context) error {
	p, err := f.signedIn(ctx, f.home)
	if err != nil {
		return err
	}
	var id uuid.UUID
	err = f.insert(ctx, &id, `INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, expires_at)
		VALUES ('werbot-cli', 'http://127.0.0.1:53111/callback', 'x', '{openid}', now() + interval '10 minutes') RETURNING id`)
	if err == nil {
		_, err = f.oauth.ApproveAuthRequest(ctx, p, id)
	}
	return err
}

func (f *flood) createsProfile(ctx context.Context) error {
	p, err := f.signedIn(ctx, f.home)
	if err != nil {
		return err
	}
	var agent uuid.UUID
	err = f.insert(ctx, &agent, "INSERT INTO agent (org_id, sponsor_user_id, name) VALUES ($1, $2, 'a' || gen_random_uuid()) RETURNING id", f.home, f.staff)
	if err == nil {
		_, _, err = f.oauth.CreateAgentProfile(ctx, p, agent, 0, "build-box")
	}
	return err
}

// asksAccess asks a for its resource, as an access of support does. A call that comes
// after the end of the access has nothing to ask for any more and is no failure.
func (f *flood) asksAccess(ctx context.Context) error {
	p := principal.Principal{UserID: f.staff, OrgID: f.a.ID, Role: principal.RoleAdmin, SupportRequestID: &f.request}
	_, err := f.access.CreateRequest(ctx, p, access.CreateRequestInput{ResourceID: &f.resource, Reason: "x"})
	if err == nil || errors.Is(err, apperr.ErrResourceExhausted) {
		return err
	}
	var left int
	if e := f.insert(ctx, &left, "SELECT count(*) FROM membership WHERE support_request_id = $1 AND disabled_at IS NULL", f.request); e == nil && left == 0 {
		return nil
	}
	return err
}

// TestSwitchesDoNotHoldUpTheEnd: staff cannot keep an owner from ending the access by
// switches to an organization of its own, each from another session, however many it
// makes at once.
func TestSwitchesDoNotHoldUpTheEnd(t *testing.T) { endsBeside(t, (*flood).switches) }

// TestApprovalsDoNotHoldUpTheEnd: nor by sign-ins and agent profiles that it approves
// at home, which lock the account in the same way.
func TestApprovalsDoNotHoldUpTheEnd(t *testing.T) {
	for name, call := range map[string]func(*flood, context.Context) error{
		"device code": (*flood).approvesDevice, "sign-in": (*flood).approvesSignIn, "agent profile": (*flood).createsProfile,
	} {
		t.Run(name, func(t *testing.T) { endsBeside(t, call) })
	}
}

// TestAccessRequestsDoNotHoldUpTheEnd: nor by access requests to the organization, which
// lock the membership itself.
func TestAccessRequestsDoNotHoldUpTheEnd(t *testing.T) { endsBeside(t, (*flood).asksAccess) }

// endsBeside checks that Revoke ends an access of staff while call goes on, and that
// call is refused by its limit.
func endsBeside(t *testing.T, call func(*flood, context.Context) error) {
	t.Helper()
	f := newFlood(t)
	r := f.active(t)
	f.request = r.ID
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var workers sync.WaitGroup
	defer workers.Wait()
	defer stop()
	var done, refused atomic.Int64
	for range floodWorkers {
		workers.Go(func() {
			for ctx.Err() == nil {
				switch err := call(f, ctx); {
				case err == nil:
					done.Add(1)
				case errors.Is(err, apperr.ErrResourceExhausted):
					refused.Add(1)
				case ctx.Err() == nil:
					assert.NoError(t, err)
					return
				}
			}
		})
	}
	require.Eventually(t, func() bool { return done.Load() > 0 }, 20*time.Second, time.Millisecond, "control: the calls work")

	end, cancel := context.WithTimeout(t.Context(), revokeWithin)
	defer cancel()
	start := time.Now()
	got, err := f.svc.Revoke(end, owner(f.a.ID, f.a.Owner), r.ID)
	t.Logf("Revoke took %v beside %d calls and %d refused ones", time.Since(start), done.Load(), refused.Load())
	require.NoError(t, err, "the access is %s", f.now(t, r.ID).Status)
	assert.Equal(t, "revoked", got.Status)
	assert.Zero(t, f.letIn(t, r), "nobody is let in any more")
	require.Eventually(t, func() bool { return refused.Load() > 0 }, 20*time.Second, time.Millisecond, "the calls went on")
	stop()
	workers.Wait()
	f.cleaned(t, r)
}

// cleaned waits until the job has done what the clean-up of r left. A cancelled call can
// still have the account for a moment, and the job then leaves r to its next run.
func (s *stand) cleaned(t *testing.T, r Request) {
	t.Helper()
	require.Eventually(t, func() bool { return s.svc.Expire(t.Context()) == nil && s.members(t, r) == 0 }, 20*time.Second, 10*time.Millisecond)
}
