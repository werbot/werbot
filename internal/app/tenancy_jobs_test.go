package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// TestOrgJobArgsCarryOrg: the JSON args of every organization job kind carry
// the organization as a non-nil "org_id", which tenancy.Middleware reads.
func TestOrgJobArgsCarryOrg(t *testing.T) {
	a := uuid.New()
	for _, args := range []river.JobArgs{
		export.ExportArgs{Org: a, SinkID: uuid.New()},
		session.QuerylogIngestArgs{Org: a, SessionID: uuid.New()},
		session.RecordingLockArgs{OrgID: a, SessionID: uuid.New()},
		orglife.ExportArgs{Org: a, ExportID: uuid.New()},
		orglife.PurgeOwnArgs{Org: a},
		hostmodules.NotifyChannelArgs{Org: a, Channel: "x"},
	} {
		raw, err := json.Marshal(args)
		require.NoError(t, err)
		org, ok := tenancy.ArgsOrg(raw)
		assert.True(t, ok, args.Kind())
		assert.Equal(t, a, org, args.Kind())
		assert.False(t, tenancy.SystemJobs[args.Kind()], "%s is an organization kind", args.Kind())
	}
}

// TestOrgJobUniqueKeyIncludesOrg: recording.lock of the same session in two
// organizations is two jobs; the same organization again is a duplicate.
func TestOrgJobUniqueKeyIncludesOrg(t *testing.T) {
	pool, _ := dbtest.New(t)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{}) // insert only
	require.NoError(t, err)
	sid, a, b := uuid.New(), uuid.New(), uuid.New()
	for _, org := range []uuid.UUID{a, b} {
		res, err := client.Insert(t.Context(), session.RecordingLockArgs{OrgID: org, SessionID: sid}, nil)
		require.NoError(t, err)
		assert.False(t, res.UniqueSkippedAsDuplicate, "a job of organization %s", org)
	}
	res, err := client.Insert(t.Context(), session.RecordingLockArgs{OrgID: a, SessionID: sid}, nil)
	require.NoError(t, err)
	assert.True(t, res.UniqueSkippedAsDuplicate, "the job of A again")
	var n int
	require.NoError(t, dbtest.SystemPool(t, pool).QueryRow(t.Context(),
		"SELECT count(*) FROM river_job WHERE kind = 'recording.lock'").Scan(&n))
	assert.Equal(t, 2, n)
}

// orglessExport is an audit.export job whose args have no org_id.
type orglessExport struct {
	SinkID uuid.UUID `json:"sink_id"`
}

func (orglessExport) Kind() string                 { return "audit.export" }
func (orglessExport) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueExport} }

// TestServeCancelsJobWithoutOrg: the server's River client runs an
// organization job with org_id and cancels one without it, unworked.
func TestServeCancelsJobWithoutOrg(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	org := dbtest.Org(t, pool)
	startServe(t, config.Config{HTTPAddr: freeAddr(t)}, pool, nil, nil, slog.New(slog.DiscardHandler))

	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{}) // insert only
	require.NoError(t, err)
	state := func(args river.JobArgs) (string, []byte) {
		res, err := client.Insert(context.Background(), args, nil)
		require.NoError(t, err)
		var st string
		var errs []byte
		require.Eventually(t, func() bool {
			require.NoError(t, sys.QueryRow(context.Background(), "SELECT state::text, coalesce(errors::text, '') FROM river_job WHERE id = $1",
				res.Job.ID).Scan(&st, &errs))
			return st != "available" && st != "running"
		}, 5*time.Second, 50*time.Millisecond)
		return st, errs
	}
	sink := uuid.New()
	st, _ := state(export.ExportArgs{Org: org, SinkID: sink})
	assert.Equal(t, "completed", st, "control: the job with org_id runs")

	st, errs := state(orglessExport{SinkID: sink})
	assert.Equal(t, "cancelled", st, "the job without org_id never runs")
	assert.Contains(t, string(errs), tenancy.ErrJobWithoutOrg.Error())
}

// TestCoreJobKindsClassified: every job kind the server registers (the
// workers of newServices, the license jobs and notify.channel of
// initModules) is a system kind or has args with a non-optional "org_id"
// uuid; tenancy.Middleware would cancel any other kind's every job.
func TestCoreJobKindsClassified(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	_, err := initModules(t.Context(), http.NewServeMux(), s.pool, s.d, []sdk.Module{quietModule}, &subscriptions{},
		metrics.NewRegistry(), 0, safehttp.Allow{}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	kinds := registeredKinds(t, s.d.workers)
	require.Contains(t, kinds, "notify.channel", "control: the channel worker of initModules is listed")
	require.Contains(t, kinds, "license.check", "control: the license jobs are listed")
	require.Contains(t, kinds, "orglife.export")
	for kind, args := range kinds {
		assert.True(t, tenancy.SystemJobs[kind] || carriesOrg(args), "job kind %q is neither in tenancy.SystemJobs nor has an org_id", kind)
	}
}

// registeredKinds are the job kinds of workers with their args types. River
// has no API that lists them: the test reads its registry by reflection.
func registeredKinds(t *testing.T, workers *river.Workers) map[string]reflect.Type {
	t.Helper()
	const changed = "river.Workers no longer keeps workersMap[kind].jobArgs: update this test"
	m := reflect.ValueOf(workers).Elem().FieldByName("workersMap")
	if m.Kind() != reflect.Map || m.Type().Key().Kind() != reflect.String || m.Type().Elem().Kind() != reflect.Struct {
		t.Fatal(changed)
	}
	kinds := map[string]reflect.Type{}
	for it := m.MapRange(); it.Next(); {
		args := it.Value().FieldByName("jobArgs")
		if args.Kind() != reflect.Interface || args.IsNil() {
			t.Fatal(changed)
		}
		kinds[it.Key().String()] = args.Elem().Type()
	}
	return kinds
}

// carriesOrg reports whether args is a struct with a uuid field always
// marshaled as "org_id" (no omitempty, no pointer).
func carriesOrg(args reflect.Type) bool {
	if args.Kind() != reflect.Struct {
		return false
	}
	for i := range args.NumField() {
		f := args.Field(i)
		if f.Tag.Get("json") == "org_id" && f.Type == reflect.TypeFor[uuid.UUID]() {
			return true
		}
	}
	return false
}
