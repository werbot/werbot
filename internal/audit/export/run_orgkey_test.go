package export

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// sealedSink is the stored secret and key id of sink as text.
func (e *runEnv) sealedSink(t *testing.T, sink uuid.UUID) (s string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"SELECT key_id || ' ' || encode(secret_ciphertext, 'hex') FROM audit_sink WHERE id = $1", sink).Scan(&s))
	return s
}

// otherOrg is the same server for a new organization.
func (e *runEnv) otherOrg(t *testing.T) *runEnv {
	t.Helper()
	b := *e
	b.org = dbtest.Org(t, e.pool)
	return &b
}

// installationSink is a webhook sink to h as a server before the organization
// keys left it: its secret has the installation key.
func (e *runEnv) installationSink(t *testing.T, h *hook) uuid.UUID {
	t.Helper()
	ct, kid, err := e.box.Seal([]byte(`{"current":"` + NewWebhookSecret() + `"}`))
	require.NoError(t, err)
	return e.insertSink(t, "webhook", "ocsf", []string{"audit"}, []byte(`{"url":"`+h.srv.URL+`"}`), ct, &kid)
}

// delivers runs sink until h has got want in this order.
func (e *runEnv) delivers(t *testing.T, sink uuid.UUID, h *hook, want ...uuid.UUID) {
	t.Helper()
	require.NoError(t, e.runUntil(t, sink, func(error) bool { return len(h.all()) >= len(want) }))
	assert.Equal(t, want, h.all())
}

// TestRunKeyErrorLosesNothing: while the data key of an organization is
// missing, unknown to this server or not given by the database, a sink whose
// secret needs it delivers nothing, says why and keeps its position, chain and
// secret. Its other sink and the one of another organization deliver. With the
// key back the missed events go out in order.
func TestRunKeyErrorLosesNothing(t *testing.T) {
	for name, c := range map[string]struct {
		reason string
		fail   func(t *testing.T, e *runEnv) (repair func())
	}{
		"missing": {"the organization has no data key", func(t *testing.T, e *runEnv) func() {
			var wrapped []byte
			var id string
			require.NoError(t, e.sys.QueryRow(t.Context(), "DELETE FROM org_key WHERE org_id = $1 RETURNING wrapped, wrap_key_id", e.org).Scan(&wrapped, &id))
			return func() {
				e.exec(t, "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, $2, $3)", e.org, wrapped, id)
			}
		}},
		"unknown": {"it was encrypted with a key this server does not have", func(t *testing.T, e *runEnv) func() {
			e.exec(t, "UPDATE org_key SET wrap_key_id = '00000000' WHERE org_id = $1", e.org)
			return func() { e.exec(t, "UPDATE org_key SET wrap_key_id = $1 WHERE org_id = $2", e.box.KeyID(), e.org) }
		}},
		"no answer": {"the data key of the organization could not be read", func(t *testing.T, e *runEnv) func() {
			tx, err := dbtest.OwnerPool(t, e.pool).Begin(t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
			_, err = tx.Exec(t.Context(), "LOCK TABLE org_key IN ACCESS EXCLUSIVE MODE")
			require.NoError(t, err)
			return func() { require.NoError(t, tx.Rollback(t.Context())) }
		}},
		"not in time": {"the data key of the organization could not be read", func(t *testing.T, e *runEnv) func() {
			keys := e.deps.Keys.Pool()
			conns := keys.AcquireAllIdle(t.Context())
			for len(conns) < int(keys.Config().MaxConns) {
				c, err := keys.Acquire(t.Context())
				require.NoError(t, err)
				conns = append(conns, c)
			}
			release := func() {
				for _, c := range conns {
					c.Release()
				}
			}
			t.Cleanup(release) // a second time does nothing
			return release
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRunEnv(t)
			b := e.otherOrg(t)
			h, hOld, hB := newHook(t), newHook(t), newHook(t)
			sink, old, sinkB := e.webhookSink(t, h, "ocsf"), e.installationSink(t, hOld), b.webhookSink(t, hB, "ocsf")
			first := e.event(t, "member.invite")
			e.delivers(t, sink, h, first) // positive control
			before, sealed, sealedB := e.state(t, sink), e.sealedSink(t, sink), b.sealedSink(t, sinkB)
			// Before the failure: the transaction of "no answer" holds back later events.
			second, third, ofB := e.event(t, "member.remove"), e.event(t, "member.invite"), b.event(t, "member.invite")

			repair := c.fail(t, e)
			e.deps.Keys.Forget(e.org)
			prev := slog.Default()
			slog.SetDefault(e.deps.Logger)
			t.Cleanup(func() { slog.SetDefault(prev) })

			text := "sink secret cannot be opened: " + c.reason
			err := Run(t.Context(), e.deps, e.org, sink)
			require.EqualError(t, err, text)
			require.ErrorIs(t, err, ErrSecret)
			s := e.state(t, sink)
			require.NotNil(t, s.LastError)
			assert.Equal(t, text, *s.LastError)
			assert.NotNil(t, s.FailingSince)
			s.LastError, s.FailingSince = nil, nil
			assert.Equal(t, before, s, "position, chain and switch stay")
			assert.Equal(t, sealed, e.sealedSink(t, sink))
			assert.Contains(t, e.logs.String(), "org_id="+e.org.String())
			assert.Contains(t, e.logs.String(), "sink="+sink.String())
			e.delivers(t, old, hOld, first, second, third)
			b.delivers(t, sinkB, hB, ofB)
			assert.Equal(t, []uuid.UUID{first}, h.all())

			repair()
			e.delivers(t, sink, h, first, second, third)
			_, bodies, _ := h.take()
			checkChain(t, bodies, e.state(t, sink).Chain)
			assert.Nil(t, e.state(t, sink).LastError)
			assert.Equal(t, sealedB, b.sealedSink(t, sinkB))
		})
	}
}

// TestRunMakesNoKey: a run of an organization that lost its key leaves it
// without one.
func TestRunMakesNoKey(t *testing.T) {
	e := newRunEnv(t)
	sink := e.webhookSink(t, newHook(t), "native")
	e.exec(t, "DELETE FROM org_key WHERE org_id = $1", e.org)
	e.deps.Keys.ForgetAll()
	require.ErrorIs(t, Run(t.Context(), e.deps, e.org, sink), ErrSecret)
	var n int
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM org_key WHERE org_id = $1", e.org).Scan(&n))
	assert.Zero(t, n)
}

// TestRunOnOneConnection: a run whose transaction holds the only shared
// connection still gets a key that is not cached.
func TestRunOnOneConnection(t *testing.T) {
	e := newRunEnv(t)
	h := newHook(t)
	sink := e.webhookSink(t, h, "native")
	id := e.event(t, "member.invite")
	cfg := e.pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	keys, err := orgkey.New(t.Context(), one, e.box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	e.deps.Pool, e.deps.Keys = one, keys
	e.delivers(t, sink, h, id)
}
