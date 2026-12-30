package inventory_test

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestHostKeysOnOneConnection: the keys do not wait for the shared pool, not
// even when the caller holds its only connection and nothing is cached.
func TestHostKeysOnOneConnection(t *testing.T) {
	e := gwSetup(t)
	ctxB, orgB := e.otherOrg(t)
	pool := e.poolIn(e.ctx, t, "edge")
	tok, want := e.token(t, pool, 0), e.listed(e.ctx, t)
	cfg := e.pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	keys, err := orgkey.New(t.Context(), one, e.box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	e.gw = inventory.NewGateways(one, e.ca, keys, "https://web.example")

	assert.Equal(t, want, e.listed(e.ctx, t))
	keys.ForgetAll()
	assert.Equal(t, want, e.endpoints(e.ctx, t, e.org))
	keys.ForgetAll()
	assert.Equal(t, want[pool], lineOf(t, e.enroll(t, tok, "gw").HostKeyPEM))
	_, err = e.gw.CreateSystemJoinToken(t.Context(), orgB)
	require.NoError(t, err, "the first pool of B makes its key")
	assert.Len(t, e.listed(ctxB, t), 1)
}

// TestCachedHostKeyNeedsNoQuery: enrollment, reconnect, certificate renewal and
// the lists ask the database for no key that is cached.
func TestCachedHostKeyNeedsNoQuery(t *testing.T) {
	e := gwSetup(t)
	pool := e.poolIn(e.ctx, t, "edge")
	tok := e.token(t, pool, 0)
	e.keys.ForgetAll()
	asked := func() int64 { return e.keys.Pool().Stat().AcquireCount() }
	start := asked()
	e.enroll(t, tok, "gw")
	require.Equal(t, start+1, asked(), "positive control: the first one reads the key")

	en := e.enroll(t, tok, "gw-2")
	_, err := e.gw.Authenticate(t.Context(), pool, en.InstanceID, parseCert(t, en.CertPEM).SerialNumber.Text(16))
	require.NoError(t, err)
	_, err = e.gw.Renew(t.Context(), en.InstanceID, csr(t))
	require.NoError(t, err)
	e.listed(e.ctx, t)
	e.endpoints(e.ctx, t, e.org)
	assert.Equal(t, start+1, asked())
}

// takeKeyConns takes every connection the keys have; release gives them back.
func takeKeyConns(t *testing.T, keys *orgkey.Keys) (release func()) {
	t.Helper()
	conns := keys.Pool().AcquireAllIdle(t.Context())
	for len(conns) < int(keys.Pool().Config().MaxConns) {
		c, err := keys.Pool().Acquire(t.Context())
		require.NoError(t, err)
		conns = append(conns, c)
	}
	release = func() {
		for _, c := range conns {
			c.Release()
		}
	}
	t.Cleanup(release) // a second time does nothing
	return release
}

// TestPoolListDatabaseFailure: a database that does not give the key is no
// broken key. The lists fail as a whole, so that no client drops a pool it has
// pinned; an organization whose key is cached goes on.
func TestPoolListDatabaseFailure(t *testing.T) {
	e := gwSetup(t)
	ctxB, _ := e.otherOrg(t)
	e.poolIn(e.ctx, t, "edge")
	e.poolIn(ctxB, t, "edge")
	want := e.listed(e.ctx, t) // positive control
	e.keys.Forget(e.org)
	tx, err := dbtest.OwnerPool(t, e.pool).Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	_, err = tx.Exec(t.Context(), "LOCK TABLE org_key IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	logs := logTo(t)
	_, err = e.gw.List(e.ctx)
	require.ErrorIs(t, err, apperr.ErrUnavailable)
	assert.Contains(t, logs.String(), "57014", "the log has the cause")
	for _, line := range e.listed(ctxB, t) {
		assert.True(t, strings.HasPrefix(line, "ssh-ed25519 "), line)
	}

	require.NoError(t, tx.Rollback(t.Context()))
	assert.Equal(t, want, e.listed(e.ctx, t))
}

// TestHostKeyNotReadInTime: while the key of an organization is not read in
// time, its lists, enrollments and new pools are Unavailable with fixed words,
// each with one log line; nothing is stored or spent. A changed address is
// stored. A caller that leaves meanwhile writes no line.
func TestHostKeyNotReadInTime(t *testing.T) {
	e := gwSetup(t)
	pool := e.poolIn(e.ctx, t, "edge")
	tok := e.token(t, pool, 0)
	want := e.endpoints(e.ctx, t, e.org) // positive control
	calls := map[string]func(context.Context) error{
		pool.String() + " list":      func(ctx context.Context) error { _, err := e.gw.List(ctx); return err },
		pool.String() + " endpoints": func(ctx context.Context) error { _, err := e.gw.PoolEndpoints(ctx, e.org); return err },
		pool.String() + " enroll": func(ctx context.Context) error {
			_, err := e.gw.Enroll(ctx, enrollReq(tok, csr(t), "gw"))
			return err
		},
		"second create": func(ctx context.Context) error { _, err := e.gw.Create(ctx, "second"); return err },
		"local system":  func(ctx context.Context) error { _, err := e.gw.CreateSystemJoinToken(ctx, e.org); return err },
	}
	e.keys.Forget(e.org)
	release := takeKeyConns(t, e.keys)
	logs := logTo(t)
	// all runs every call at once and returns their errors by name.
	all := func(ctx context.Context) map[string]error {
		var mu sync.Mutex
		var wg sync.WaitGroup
		out := map[string]error{}
		for name, call := range calls {
			wg.Go(func() {
				err := call(ctx)
				mu.Lock()
				defer mu.Unlock()
				out[name] = err
			})
		}
		wg.Wait()
		return out
	}

	ctx, leave := context.WithCancel(e.ctx)
	time.AfterFunc(300*time.Millisecond, leave)
	for name, err := range all(ctx) {
		require.ErrorIs(t, err, context.Canceled, name)
	}
	assert.Empty(t, logs.String())
	for name, err := range all(e.ctx) {
		require.EqualError(t, err, "the key of a gateway cannot be read now: unavailable", name)
		gateway, _, _ := strings.Cut(name, " ")
		assert.Contains(t, logs.String(), "org_id="+e.org.String()+" gateway="+gateway+" err=", name)
	}
	assert.Equal(t, len(calls), strings.Count(logs.String(), "\n"), logs.String())
	assert.Equal(t, 0, e.uses(t, tok))
	assert.Equal(t, 1, e.pools(t, e.org))
	g, err := e.gw.Update(e.ctx, pool, "new.example.com:22", "", nil)
	require.NoError(t, err)
	assert.Empty(t, g.HostKey)
	assert.Equal(t, "new.example.com:22", e.text(t, "SELECT ssh_address FROM gateway WHERE id = $1", pool))

	release()
	assert.Equal(t, want, e.endpoints(e.ctx, t, e.org))
	assert.Equal(t, want[pool], lineOf(t, e.enroll(t, tok, "gw").HostKeyPEM))
}

// TestWaitForKeyHoldsNoConnection: lists and enrollments of one organization
// that wait for its key, as many as the server has connections, do not hold up
// the list of another one.
func TestWaitForKeyHoldsNoConnection(t *testing.T) {
	e := gwSetup(t)
	ctxB, _ := e.otherOrg(t)
	pool := e.poolIn(e.ctx, t, "edge")
	e.poolIn(ctxB, t, "edge")
	tok := e.token(t, pool, 0)
	cfg := e.pool.Config()
	cfg.MaxConns = 4
	four, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(four.Close)
	e.gw = inventory.NewGateways(four, e.ca, e.keys, "https://web.example")
	wantB := e.listed(ctxB, t)

	list := func(int) error { _, err := e.gw.List(e.ctx); return err }
	endpoints := func(int) error { _, err := e.gw.PoolEndpoints(e.ctx, e.org); return err }
	enroll := func(i int) error {
		_, err := e.gw.Enroll(t.Context(), enrollReq(tok, csr(t), "gw-"+strconv.Itoa(i)))
		return err
	}
	for name, calls := range map[string][]func(int) error{
		"lists":       {list, list, list, list},
		"endpoints":   {endpoints, endpoints, endpoints, endpoints},
		"enrollments": {enroll, enroll, enroll, enroll},
	} {
		t.Run(name, func(t *testing.T) {
			e.keys.Forget(e.org)
			release := takeKeyConns(t, e.keys)
			start := four.Stat().AcquireCount()
			errs := make(chan error, len(calls))
			for i, call := range calls {
				go func() { errs <- call(i) }()
			}
			require.Eventually(t, func() bool { return four.Stat().AcquireCount() >= start+int64(len(calls)) }, 3*time.Second, time.Millisecond)

			ctx, cancel := context.WithTimeout(ctxB, time.Second)
			defer cancel()
			assert.Equal(t, wantB, e.listed(ctx, t))
			assert.Empty(t, errs, "positive control: all still wait")
			release()
			for range calls {
				require.NoError(t, <-errs)
			}
		})
	}
}

// TestDeadTokenLearnsNothingOfTheKey: while the host key of a pool cannot be
// read, a revoked, a spent and an expired token are refused as ever. The key is
// not asked for and nothing is logged; a valid token learns that it cannot be read.
func TestDeadTokenLearnsNothingOfTheKey(t *testing.T) {
	e := gwSetup(t)
	ctxB, _ := e.otherOrg(t)
	tokB := e.tokenIn(ctxB, t, e.poolIn(ctxB, t, "edge"))
	pool := e.poolIn(e.ctx, t, "edge")
	valid, spent, expired := e.token(t, pool, 0), e.token(t, pool, 1), e.token(t, pool, 0)
	id, revoked, _, err := e.gw.CreateJoinToken(e.ctx, pool, 0, 0)
	require.NoError(t, err)
	dead := map[string]string{"spent": spent, "expired": expired, "revoked": revoked}
	e.enroll(t, spent, "gw") // positive control
	e.exec(t, "UPDATE gateway_join_token SET expires_at = now() - interval '1 second' WHERE token_hash = sha256($1::bytea)", []byte(secret(expired)))
	require.NoError(t, e.gw.RevokeJoinToken(e.ctx, id))
	e.loseKey(t, e.org)
	logs, asked := logTo(t), e.keys.Pool().Stat().AcquireCount()

	for name, tok := range dead {
		_, err := e.gw.Enroll(t.Context(), enrollReq(tok, csr(t), "gw-2"))
		require.ErrorIs(t, err, inventory.ErrInvalidJoinToken, name)
	}
	assert.Equal(t, asked, e.keys.Pool().Stat().AcquireCount())
	assert.Empty(t, logs.String())
	_, err = e.gw.Enroll(t.Context(), enrollReq(valid, csr(t), "gw-2"))
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Greater(t, e.keys.Pool().Stat().AcquireCount(), asked)
	e.enroll(t, tokB, "gw-b")
}

// TestBrokenPoolLoggedHourly: a pool is due once an hour, whatever the others do.
func TestBrokenPoolLoggedHourly(t *testing.T) {
	due, now, a, b := inventory.Hourly(), time.Now(), uuid.New(), uuid.New()
	assert.True(t, due(a, now))
	assert.False(t, due(a, now.Add(59*time.Minute)))
	assert.True(t, due(b, now.Add(59*time.Minute)))
	assert.True(t, due(a, now.Add(time.Hour)))
	assert.False(t, due(a, now.Add(time.Hour)))
}
