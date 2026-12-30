package modules

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/sdk"
)

// keepHost initializes module name (OSS) with cfg and returns its Host.
func keepHost(t *testing.T, cfg Config, m sdk.Module) sdk.Host {
	t.Helper()
	var h sdk.Host
	m.Init = func(_ context.Context, host sdk.Host) error { h = host; return nil }
	newTestHost(t, cfg, grants{}, m)
	return h
}

func TestHostAuth(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	auth := keepHost(t, Config{Pool: pool}, sdk.Module{Name: "t"}).Auth()

	_, err := auth.Principal(t.Context())
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	_, err = auth.RequireRole(t.Context(), principal.RoleOwner)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	member := sessionCtx(t, pool, f.OrgID, f.MemberID, time.Minute)
	p, err := auth.Principal(member)
	require.NoError(t, err)
	assert.Equal(t, f.MemberID, p.UserID)
	assert.Equal(t, f.OrgID, p.OrgID)
	assert.Equal(t, principal.RoleMember, p.Role)
	assert.Nil(t, p.AgentID)
	require.NotNil(t, p.MFAAt)
	_, err = auth.RequireRole(member, principal.RoleOwner, principal.RoleAdmin)
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	p, err = auth.RequireRole(sessionCtx(t, pool, f.OrgID, f.OwnerID, -1), principal.RoleOwner, principal.RoleAdmin)
	require.NoError(t, err, "positive control: owner")
	assert.Equal(t, f.OwnerID, p.UserID)

	box := newTestBox(t)
	dbtest.Fixture{}.TOTP(t, pool, box, f.OwnerID)
	require.NoError(t, auth.RequireFreshMFA(sessionCtx(t, pool, f.OrgID, f.OwnerID, time.Minute)), "positive control: fresh factor")
	err = auth.RequireFreshMFA(sessionCtx(t, pool, f.OrgID, f.OwnerID, 6*time.Minute))
	var ce *connect.Error
	require.ErrorAs(t, err, &ce)
	assert.Equal(t, connect.CodePermissionDenied, ce.Code())
	assert.Equal(t, "mfa required", ce.Message())
}

func newTestBox(t *testing.T) *secretbox.Box {
	t.Helper()
	box, err := secretbox.New(bytes.Repeat([]byte{3}, 32), nil)
	require.NoError(t, err)
	return box
}

func TestHostServices(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	ctx := t.Context()
	var logs bytes.Buffer
	reg := metrics.NewRegistry()
	mails := &dbtest.Mails{}
	cfg := Config{Pool: pool, Box: newTestBox(t), Metrics: reg, Emails: mails, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	const name = "t"
	h := keepHost(t, cfg, sdk.Module{Name: name, MailTemplates: map[string]sdk.MailTemplate{
		"alert": {Subject: "Alert {{.what}}", HTML: `{{define "content"}}{{.what}}{{end}}`},
	}})

	t.Run("audit", func(t *testing.T) {
		require.NoError(t, dbx.InOrg(ctx, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			require.NoError(t, h.Audit(ctx, tx, sdk.AuditEvent{OrgID: f.OrgID, ActorUserID: &f.OwnerID, Action: "t.change",
				TargetType: "t", TargetID: "1", Data: struct {
					N int `json:"n"`
				}{7}}))
			require.NoError(t, h.Audit(ctx, tx, sdk.AuditEvent{OrgID: f.OrgID, ActorUserID: &f.OwnerID, Action: "t.marks",
				Data: map[string]any{"n": 7, "support_request_id": uuid.New()}}))
			assert.Error(t, h.Audit(ctx, tx, sdk.AuditEvent{Action: "t.bad", Data: []int{1}}), "data must be an object")
			return nil
		}))
		// An event of no organization is written in a system tx (Host.System).
		require.NoError(t, dbx.System(ctx, pool, dbx.ReasonModule, func(tx pgx.Tx) error {
			return h.Audit(ctx, tx, sdk.AuditEvent{Action: "t.tick"})
		}))
		var kind, data string
		var org *uuid.UUID
		require.NoError(t, sys.QueryRow(ctx, "SELECT actor_kind, data::text, org_id FROM audit_event WHERE action = 't.change'").Scan(&kind, &data, &org))
		assert.Equal(t, "user", kind)
		assert.JSONEq(t, `{"n": 7}`, data)
		assert.Equal(t, &f.OrgID, org)
		require.NoError(t, sys.QueryRow(ctx, "SELECT data::text FROM audit_event WHERE action = 't.marks'").Scan(&data))
		assert.JSONEq(t, `{"n": 7}`, data, "a module cannot mark its event as one of support, and still gets it")
		require.NoError(t, sys.QueryRow(ctx, "SELECT actor_kind, org_id FROM audit_event WHERE action = 't.tick'").Scan(&kind, &org))
		assert.Equal(t, "system", kind)
		assert.Nil(t, org, "uuid.Nil: no organization")
	})

	t.Run("audit address", func(t *testing.T) {
		write := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			assert.NoError(t, dbx.InOrg(r.Context(), pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
				if err := h.Audit(r.Context(), tx, sdk.AuditEvent{OrgID: f.OrgID, Action: "t.ip.shown"}); err != nil {
					return err
				}
				return h.Audit(r.Context(), tx, sdk.AuditEvent{OrgID: f.OrgID, Action: "t.ip.hidden", HideIP: true})
			}))
		})
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
		req.RemoteAddr = "203.0.113.7:1234"
		clientip.Middleware(nil)(write).ServeHTTP(httptest.NewRecorder(), req)
		var got string
		require.NoError(t, sys.QueryRow(ctx, `SELECT string_agg(action || ' ' || coalesce(host(ip), 'none'), ', ' ORDER BY action)
			FROM audit_event WHERE action LIKE 't.ip.%'`).Scan(&got))
		assert.Equal(t, "t.ip.hidden none, t.ip.shown 203.0.113.7", got)
	})

	t.Run("seal", func(t *testing.T) {
		ct, keyID, err := h.Seal([]byte("secret"))
		require.NoError(t, err)
		assert.NotContains(t, string(ct), "secret")
		plain, err := h.Open(ct, keyID)
		require.NoError(t, err)
		assert.Equal(t, "secret", string(plain))
	})

	t.Run("notify after commit", func(t *testing.T) {
		conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig.Copy())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close(context.Background()) })
		_, err = conn.Exec(ctx, "LISTEN werbot_test_t")
		require.NoError(t, err)
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		require.NoError(t, h.Notify(ctx, tx, "werbot_test_t", "p"))
		wctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, err = conn.WaitForNotification(wctx)
		cancel()
		assert.Error(t, err, "nothing before commit")
		require.NoError(t, tx.Commit(ctx))
		wctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		n, err := conn.WaitForNotification(wctx)
		require.NoError(t, err)
		assert.Equal(t, "p", n.Payload)
		assert.Error(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return h.Notify(ctx, tx, "Bad-Channel", "") }))
	})

	t.Run("allow", func(t *testing.T) {
		dbtest.FreshRateWindow()
		for i := range 2 {
			ok, wait, err := h.Allow(ctx, "k", 2, time.Minute)
			require.NoError(t, err)
			assert.True(t, ok, i)
			assert.Zero(t, wait)
		}
		ok, wait, err := h.Allow(ctx, "k", 2, time.Minute)
		require.NoError(t, err)
		assert.False(t, ok)
		end := time.Now().Truncate(time.Minute).Add(time.Minute)
		assert.Positive(t, wait)
		assert.LessOrEqual(t, wait, time.Minute)
		assert.WithinDuration(t, end, time.Now().Add(wait), time.Second, "wait ends with the window")
	})

	t.Run("metrics and logger", func(t *testing.T) {
		h.Metrics().Counter("werbot_ee_t_total", "h").Inc()
		h.Metrics().Gauge("werbot_ee_t_gauge", "g", "kind", "x").Set(3)
		h.Metrics().Histogram("werbot_ee_t_seconds", "s", []float64{1}).Observe(0.5)
		rec := httptest.NewRecorder()
		reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		assert.Contains(t, rec.Body.String(), "werbot_ee_t_total 1")
		assert.Contains(t, rec.Body.String(), `werbot_ee_t_gauge{kind="x"} 3`)
		h.Logger().Info("hello")
		assert.Contains(t, logs.String(), "module="+name)
	})

	t.Run("mail", func(t *testing.T) {
		require.NoError(t, dbx.InOrg(ctx, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return h.Mail(ctx, tx, sdk.Mail{OrgID: f.OrgID, To: []string{"x@example.com", "x@example.com"}, ToRoles: []string{principal.RoleOwner},
				Template: "alert", Data: map[string]string{"what": "db"}})
		}))
		var owner string
		require.NoError(t, sys.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", f.OwnerID).Scan(&owner))
		assert.ElementsMatch(t, []string{"x@example.com", owner}, mails.To(name+".alert"), "each address once; only owners")
		assert.Error(t, dbx.InOrg(ctx, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return h.Mail(ctx, tx, sdk.Mail{OrgID: f.OrgID, To: []string{"x@example.com"}, Template: "nope"})
		}))
		many := make([]string, 51)
		for i := range many {
			many[i] = uuid.NewString() + "@example.com"
		}
		assert.Error(t, dbx.InOrg(ctx, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return h.Mail(ctx, tx, sdk.Mail{OrgID: f.OrgID, To: many, Template: "alert"})
		}), "over 50 addresses")
	})
}

// TestHostMailSkipsDisabled: Mail with ToRoles reaches the enabled owner
// and never the disabled one.
func TestHostMailSkipsDisabled(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	ctx := t.Context()
	off := dbtest.User(t, pool, f.OrgID, principal.RoleOwner)
	_, err := sys.Exec(ctx, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1", off)
	require.NoError(t, err)
	mails := &dbtest.Mails{}
	h := keepHost(t, Config{Pool: pool, Box: newTestBox(t), Metrics: metrics.NewRegistry(), Emails: mails}, sdk.Module{Name: "td",
		MailTemplates: map[string]sdk.MailTemplate{"alert": {Subject: "a", HTML: `{{define "content"}}a{{end}}`}}})

	require.NoError(t, dbx.InOrg(ctx, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return h.Mail(ctx, tx, sdk.Mail{OrgID: f.OrgID, ToRoles: []string{principal.RoleOwner}, Template: "alert"})
	}))
	email := func(id uuid.UUID) (e string) {
		require.NoError(t, sys.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", id).Scan(&e))
		return e
	}
	assert.Equal(t, []string{email(f.OwnerID)}, mails.To("td.alert"), "the enabled owner only")
}

// TestHostSafeHTTP: every module of a host gets a copy of the one safehttp
// client: special addresses refused, redirects returned, 30 s timeout.
func TestHostSafeHTTP(t *testing.T) {
	var hosts []sdk.Host
	keep := func(_ context.Context, h sdk.Host) error { hosts = append(hosts, h); return nil }
	newTestHost(t, Config{}, grants{}, sdk.Module{Name: "a", Init: keep}, sdk.Module{Name: "b", Init: keep})
	require.Len(t, hosts, 2)
	c := hosts[0].SafeHTTP()
	other := hosts[1].SafeHTTP()
	assert.Same(t, c.Transport, other.Transport, "one connection pool")
	c.Timeout = time.Millisecond
	assert.Equal(t, 30*time.Second, hosts[0].SafeHTTP().Timeout, "a change stays in the caller's copy")
	assert.Equal(t, 30*time.Second, other.Timeout)
	c.Timeout = 30 * time.Second

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	require.NoError(t, err, "positive control: the server answers another client")
	require.NoError(t, res.Body.Close())
	get := func(url string) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		require.NoError(t, err)
		res, err := c.Do(req)
		if err == nil {
			_ = res.Body.Close()
		}
		return err
	}
	assert.ErrorContains(t, get(srv.URL), "address 127.0.0.1 is not allowed")
	assert.ErrorContains(t, get("http://10.0.0.1/"), "address 10.0.0.1 is not allowed")

	assert.Equal(t, http.ErrUseLastResponse, c.CheckRedirect(nil, nil), "a redirect is the answer")
	assert.Equal(t, 30*time.Second, c.Timeout)
}

// TestSupportNotARecipient: mail of a module to the owners and admins never goes to a
// temporary member of support in the role admin, nor to organization B.
func TestSupportNotARecipient(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	dbtest.Unchanged(t, pool, dbtest.NewFullTenant(t, pool, "b").ID)
	_, request := dbtest.NewSupport(t, pool, dbtest.Tenant{ID: f.OrgID, Name: "a"})
	dbtest.GrantSupport(t, pool, request)
	mails := &dbtest.Mails{}
	h := keepHost(t, Config{Pool: pool, Box: newTestBox(t), Metrics: metrics.NewRegistry(), Emails: mails}, sdk.Module{Name: "ts",
		MailTemplates: map[string]sdk.MailTemplate{"alert": {Subject: "a", HTML: `{{define "content"}}a{{end}}`}}})
	require.NoError(t, dbx.InOrg(t.Context(), pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return h.Mail(t.Context(), tx, sdk.Mail{OrgID: f.OrgID, ToRoles: []string{principal.RoleOwner, principal.RoleAdmin}, Template: "alert"})
	}))
	rows, err := dbtest.SystemPool(t, pool).Query(t.Context(), "SELECT email FROM users WHERE id = ANY($1)", []uuid.UUID{f.OwnerID, f.AdminID})
	require.NoError(t, err)
	want, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.ElementsMatch(t, want, mails.To("ts.alert"))
}
