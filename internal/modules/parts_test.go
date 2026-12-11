package modules

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// part is the snapshot part name whose Build is build.
type part struct {
	name  string
	build func(ctx context.Context, tx pgx.Tx, orgID, poolID uuid.UUID) ([]byte, error)
}

func (p part) Name() string { return p.name }

func (p part) Build(ctx context.Context, tx pgx.Tx, orgID, poolID uuid.UUID) ([]byte, error) {
	return p.build(ctx, tx, orgID, poolID)
}

// constPart is the part of module name that always builds b.
func constPart(name string, b []byte) part {
	return part{name: name, build: func(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) ([]byte, error) { return b, nil }}
}

// partModule is module name gated by features whose Init adds p.
func partModule(name string, p sdk.SnapshotPart, features ...sdk.Feature) sdk.Module {
	return sdk.Module{Name: name, Features: features, Init: func(_ context.Context, h sdk.Host) error { h.AddSnapshotPart(p); return nil }}
}

// partsHost is the initialized host of mods on pool with the license g.
func partsHost(t *testing.T, pool *pgxpool.Pool, g grants, reg *metrics.Registry, logger *slog.Logger, mods ...sdk.Module) *Host {
	t.Helper()
	h := New(Config{Pool: pool, Metrics: reg, Logger: logger, Mutating: map[string]bool{}, Grant: g.fn,
		Subscribe: func(string, string, func(context.Context, string)) {}}, mods)
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	return h
}

func TestBuildPartsLicensed(t *testing.T) {
	pool, _ := dbtest.New(t)
	org, gw := uuid.New(), uuid.New()
	var gotOrg, gotPool uuid.UUID
	var level, readOnly string
	a := part{name: "a", build: func(ctx context.Context, tx pgx.Tx, orgID, poolID uuid.UUID) ([]byte, error) {
		gotOrg, gotPool = orgID, poolID
		if err := tx.QueryRow(ctx, "SELECT current_setting('transaction_isolation'), current_setting('transaction_read_only')").Scan(&level, &readOnly); err != nil {
			return nil, err
		}
		return []byte("part a"), nil
	}}
	mods := []sdk.Module{
		partModule("a", a, sdk.FeatureDynamicDBUsers),
		partModule("b", constPart("b", []byte("part b")), sdk.FeatureRotation),
		partModule("c", constPart("c", nil)), // OSS: always granted, but no part for this pool
		{Name: "d", Init: noopInit},          // no part at all
	}
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()

	both := partsHost(t, pool, grants{sdk.FeatureDynamicDBUsers: {Enforce: true}, sdk.FeatureRotation: {Enforce: true}}, reg, log, mods...)
	parts, failed, err := both.BuildParts(t.Context(), org, gw)
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{"a": []byte("part a"), "b": []byte("part b")}, parts, "positive control: both granted")
	assert.Empty(t, failed)
	assert.Equal(t, org, gotOrg)
	assert.Equal(t, gw, gotPool)
	assert.Equal(t, "repeatable read", level)
	assert.Equal(t, "on", readOnly)

	onlyA := partsHost(t, pool, grants{sdk.FeatureDynamicDBUsers: {Enforce: true}, sdk.FeatureRotation: {Configure: true}}, reg, log, mods...)
	parts, failed, err = onlyA.BuildParts(t.Context(), org, gw)
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{"a": []byte("part a")}, parts, "b is not enforced: no part")
	assert.Empty(t, failed)

	none := partsHost(t, nil, grants{}, reg, log, mods[3])
	parts, failed, err = none.BuildParts(t.Context(), org, gw)
	require.NoError(t, err, "no part to build: no transaction (the host has no pool)")
	assert.Nil(t, parts)
	assert.Nil(t, failed)
}

// TestBuildPartsSkipsFailedParts: a part that fails, panics, is too large or
// errors in SQL is left out and listed, logged by name only and counted;
// the other parts still build. Only a transaction error fails the build.
func TestBuildPartsSkipsFailedParts(t *testing.T) {
	pool, _ := dbtest.New(t)
	const secret = "part-payload-marker"
	fail := func(name string, f func(context.Context, pgx.Tx) ([]byte, error)) sdk.Module {
		return partModule(name, part{name: name, build: func(ctx context.Context, tx pgx.Tx, _, _ uuid.UUID) ([]byte, error) { return f(ctx, tx) }})
	}
	full := bytes.Repeat([]byte{1}, sdk.MaxSnapshotPart)
	mods := []sdk.Module{
		fail("a_err", func(context.Context, pgx.Tx) ([]byte, error) { return []byte(secret), errors.New(secret) }),
		fail("b_big", func(context.Context, pgx.Tx) ([]byte, error) { return append(bytes.Clone(full), 1), nil }),
		fail("c_panic", func(context.Context, pgx.Tx) ([]byte, error) { panic(secret) }),
		fail("d_sql", func(ctx context.Context, tx pgx.Tx) ([]byte, error) {
			_, err := tx.Exec(ctx, "SELECT 1/0")
			return nil, err
		}),
		fail("e_ends", func(ctx context.Context, tx pgx.Tx) ([]byte, error) {
			return nil, errors.Join(tx.Rollback(ctx), errors.New("x"))
		}),
		partModule("f_full", constPart("f_full", full)),
	}
	var logs bytes.Buffer
	reg := metrics.NewRegistry()
	h := partsHost(t, pool, grants{}, reg, slog.New(slog.NewTextHandler(&logs, nil)), mods...)

	parts, failed, err := h.BuildParts(t.Context(), uuid.New(), uuid.New())
	require.NoError(t, err, "a failed part never fails the build")
	assert.Equal(t, map[string][]byte{"f_full": full}, parts, "positive control: built after an SQL error of another part")
	assert.Equal(t, []string{"a_err", "b_big", "c_panic", "d_sql", "e_ends"}, failed)
	for _, name := range failed {
		assert.Contains(t, logs.String(), `msg="snapshot part failed" part=`+name)
	}
	assert.NotContains(t, logs.String(), secret, "no payload or error text in the log")
	body := scrape(t, reg)
	assert.Contains(t, body, `werbot_snapshot_part_errors_total{part="d_sql"} 1`)
	assert.NotContains(t, body, `part="f_full"`)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = h.BuildParts(ctx, uuid.New(), uuid.New())
	require.Error(t, err, "a transaction error fails the build: the tunnel retries it")
}

func TestAddSnapshotPartRules(t *testing.T) {
	ok := constPart("m", []byte("x"))
	initWith := func(name string, add func(h sdk.Host)) func() {
		return func() {
			partsHost(t, nil, grants{}, nil, slog.New(slog.DiscardHandler),
				sdk.Module{Name: name, Init: func(_ context.Context, h sdk.Host) error { add(h); return nil }})
		}
	}
	require.NotPanics(t, initWith("m", func(h sdk.Host) { h.AddSnapshotPart(ok) }), "positive control")
	assert.PanicsWithValue(t, `sdk: invalid snapshot part name "A-b"`,
		initWith("A-b", func(h sdk.Host) { h.AddSnapshotPart(constPart("A-b", nil)) }), "the module's name, but not a part name")
	assert.PanicsWithValue(t, `sdk: invalid snapshot part name "other"`,
		initWith("m", func(h sdk.Host) { h.AddSnapshotPart(constPart("other", nil)) }), "not the module's name")
	assert.PanicsWithValue(t, `sdk: snapshot part "m" already registered`,
		initWith("m", func(h sdk.Host) { h.AddSnapshotPart(ok); h.AddSnapshotPart(ok) }))
	var kept sdk.Host
	require.NotPanics(t, initWith("m", func(h sdk.Host) { kept = h }))
	assert.PanicsWithValue(t, "sdk: AddSnapshotPart called outside Init", func() { kept.AddSnapshotPart(ok) })
}

func TestSnapshotChangedNotifies(t *testing.T) {
	pool, _ := dbtest.New(t)
	got := make(chan string, 4)
	ready := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = pgnotify.Listen(ctx, pool, map[string]func(string){pgnotify.OrgChanged: func(p string) { got <- p }},
			func() { ready <- struct{}{} }, func() {})
	}()
	t.Cleanup(func() { cancel(); <-done })
	<-ready
	h := keepHost(t, Config{Pool: pool}, sdk.Module{Name: "t"})
	notify := func(org uuid.UUID, end func(pgx.Tx) error) {
		tx, err := pool.Begin(t.Context())
		require.NoError(t, err)
		require.NoError(t, h.SnapshotChanged(t.Context(), tx, org))
		require.NoError(t, end(tx))
	}

	rolledBack, committed := uuid.New(), uuid.New()
	notify(rolledBack, func(tx pgx.Tx) error { return tx.Rollback(t.Context()) })
	notify(committed, func(tx pgx.Tx) error { return tx.Commit(t.Context()) })
	select {
	case p := <-got:
		assert.Equal(t, committed.String(), p, "the rolled-back change sends nothing")
	case <-time.After(time.Second):
		t.Fatal("no werbot_org_changed within 1 s of the commit")
	}
}

func TestGatewayHostOnSnapshotInitOnly(t *testing.T) {
	log, reg := slog.New(slog.DiscardHandler), metrics.NewRegistry()
	var kept sdk.GatewayHost
	m := sdk.Module{Name: "a", Init: noopInit, InitGateway: func(_ context.Context, h sdk.GatewayHost) error {
		kept = h
		h.OnSnapshot(func(context.Context) error { return nil })
		return nil
	}}
	_, err := InitGateway(t.Context(), []sdk.Module{m}, gateway.NewLicenses(), gateway.NewRuntime(reg, log), log, reg)
	require.NoError(t, err, "positive control: OnSnapshot in InitGateway")
	assert.Nil(t, kept.SnapshotPart("a"), "no snapshot yet")
	assert.PanicsWithValue(t, "sdk: OnSnapshot called outside InitGateway", func() { kept.OnSnapshot(func(context.Context) error { return nil }) })
}

// scrape is the metrics text of reg.
func scrape(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	return strings.TrimSpace(rec.Body.String())
}
