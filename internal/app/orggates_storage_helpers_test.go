package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
	"github.com/werbot/werbot/sdk/recordings"
)

// storageFeatures are the features of the module storageModule and of the
// store kind fake_sm.
var storageFeatures = []sdk.Feature{sdk.FeatureSIEM, sdk.FeatureKMS, sdk.FeatureWORM, sdk.FeatureCloudSecrets}

// storageModule adds one hook of each storage kind and counts what the core
// asks of it: deliveries by sink, finished and held recordings by session.
type storageModule struct {
	keys  *keystoretest.Store
	until time.Time // OnFinish locks until then

	mu                         sync.Mutex
	delivered, finished, asked map[uuid.UUID]int
	held                       map[uuid.UUID]bool
}

func (m *storageModule) count(of map[uuid.UUID]int, id uuid.UUID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return of[id]
}

func (m *storageModule) OnFinish(_ context.Context, r recordings.Recording) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finished[r.SessionID]++
	return m.until, nil
}

func (m *storageModule) Held(_ context.Context, r recordings.Recording) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.asked[r.SessionID]++
	return m.held[r.SessionID], nil
}

func (m *storageModule) HoldWindows(context.Context) ([]recordings.Window, error) { return nil, nil }

// storageKeys is the key store of the module as an sdk.KeyStore.
type storageKeys struct{ *keystoretest.Store }

func (storageKeys) Feature() sdk.Feature { return sdk.FeatureKMS }

func (m *storageModule) init(_ context.Context, h sdk.Host) error {
	h.AddKeyStore(storageKeys{m.keys})
	h.AddRecordingLock(m)
	h.AddAuditSink(sdk.AuditSinkKind{Kind: "plan_siem", Feature: sdk.FeatureSIEM, Formats: []string{"native"},
		Validate: func(json.RawMessage, []byte) error { return nil },
		Deliver: func(_ context.Context, sc sdkaudit.SinkConfig, _ []sdkaudit.Record) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.delivered[sc.ID]++
			return nil
		}})
	return nil
}

// storageRig are the services of a server licensed for storageFeatures with
// the storageModule; the plans of the organizations a and b have them all.
type storageRig struct {
	stage4
	mod  *storageModule
	src  *planSource
	a, b dbtest.Fixture
}

func newStorageRig(t *testing.T) storageRig {
	t.Helper()
	r := storageRig{stage4: newStage4(t, slog.New(slog.DiscardHandler)), src: newPlanSource(),
		mod: &storageModule{keys: keystoretest.New("test"), until: time.Now().Add(240 * time.Hour).Truncate(time.Second),
			delivered: map[uuid.UUID]int{}, finished: map[uuid.UUID]int{}, asked: map[uuid.UUID]int{}, held: map[uuid.UUID]bool{}}}
	r.a, r.b = dbtest.Seed(t, r.pool), dbtest.Seed(t, r.pool)
	require.NoError(t, r.d.Plans.SetSource(r.src))
	r.d.Licenses = system.NewLicenses(system.LicenseConfig{Pool: r.pool, Keys: testLicenseKeys})
	r.license(t, storageFeatures...)
	r.plan(r.a.OrgID, storageFeatures...)
	r.plan(r.b.OrgID, storageFeatures...)
	mod := sdk.Module{Name: "storage", Features: []sdk.Feature{sdk.FeatureSIEM, sdk.FeatureKMS, sdk.FeatureWORM}, Init: r.mod.init}
	_, err := initModules(t.Context(), http.NewServeMux(), r.pool, r.d, []sdk.Module{mod}, &subscriptions{}, metrics.NewRegistry(), 0,
		safehttp.Allow{}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return r
}

// license makes features the license of the server.
func (r storageRig) license(t *testing.T, features ...sdk.Feature) {
	t.Helper()
	names := make([]string, len(features))
	for i, f := range features {
		names[i] = string(f)
	}
	storeLicense(t, r.pool, names, time.Now().AddDate(1, 0, 0))
	require.NoError(t, r.d.Licenses.Load(t.Context()))
	r.d.Plans.InvalidateAll()
}

// plan gives org a plan with features.
func (r storageRig) plan(org uuid.UUID, features ...sdk.Feature) {
	r.src.set(org, sdk.Plan{Features: features})
	r.d.Plans.Invalidate(org)
}

// work starts the jobs of the server.
func (r storageRig) work(t *testing.T) {
	t.Helper()
	require.NoError(t, r.d.Jobs.Start(context.Background()))
	t.Cleanup(func() { _ = r.d.Jobs.Stop(context.Background()) })
}

// job runs args to its end.
func (r storageRig) job(t *testing.T, args river.JobArgs) {
	t.Helper()
	res, err := r.d.Jobs.Insert(t.Context(), args, nil)
	require.NoError(t, err)
	var job string
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		require.NoError(t, r.sys.QueryRow(t.Context(), `SELECT concat_ws(' ', state, 'attempt', attempt, 'due in', scheduled_at - now(), 'errors', errors)
			FROM river_job WHERE id = $1`, res.Job.ID).Scan(&job))
		if strings.HasPrefix(job, "completed") {
			return
		}
		require.True(t, time.Now().Before(end), "%s: %s", args.Kind(), job)
	}
}

// recording inserts a recording of f, finished two days ago.
func (r storageRig) recording(t *testing.T, f dbtest.Fixture) uuid.UUID {
	t.Helper()
	id := f.StartSession(t, r.pool, f.MemberID)
	for _, sql := range []string{
		"UPDATE session SET started_at = now() - interval '3 days', ended_at = now() - interval '2 days', end_reason = 'closed' WHERE id = $1",
		`INSERT INTO recording (session_id, org_id, store, manifest_signature, verified_at)
		 SELECT id, org_id, 'fs', decode(repeat('00', 64), 'hex'), ended_at FROM session WHERE id = $1`,
	} {
		_, err := r.sys.Exec(t.Context(), sql, id)
		require.NoError(t, err)
	}
	return id
}
