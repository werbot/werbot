package app

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
	sdkaudit "github.com/werbot/werbot/sdk/audit"
)

// newServices registers the audit export, partition, retention and
// recording jobs on the River client.
func TestServeRegistersAuditExport(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	for _, id := range []string{"audit.export.schedule", "audit.partitions", "audit.retention", "recording.retention"} {
		assert.True(t, s.d.Jobs.PeriodicJobs().RemoveByID(id), id)
	}
}

// newServices hands one sink kind registry and the license grant to both
// AuditSinkService and the audit.export job: a module kind is refused while
// its feature is not licensed, then stored and delivered by the job.
func TestAuditSinkKindsWired(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	delivered := make(chan int, 16)
	require.NoError(t, s.d.SinkKinds.Add(sdk.AuditSinkKind{Kind: "wired_siem", Feature: "siem_test", Formats: []string{"ocsf"},
		Validate: func(json.RawMessage, []byte) error { return nil },
		Deliver: func(_ context.Context, _ sdkaudit.SinkConfig, recs []sdkaudit.Record) error {
			select {
			case delivered <- len(recs):
			default:
			}
			return nil
		}}))
	ctx, _, _ := s.org(t, "owner")
	p, _ := principal.From(ctx)
	in := audit.Sink{Name: "wired", Kind: "wired_siem", Format: "ocsf", Categories: []string{"audit"},
		ConfigJSON: json.RawMessage(`{}`), Enabled: true}
	_, _, err := s.d.Sinks.Create(ctx, p, in, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "no license loaded")

	s.d.Licenses = system.NewLicenses(system.LicenseConfig{Pool: s.pool, Keys: testLicenseKeys})
	_, err = initModules(ctx, http.NewServeMux(), s.pool, s.d, nil, &subscriptions{}, metrics.NewRegistry(), 0, safehttp.Allow{}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	storeLicense(t, s.pool, []string{"siem_test"}, time.Now().AddDate(1, 0, 0))
	require.NoError(t, s.d.Licenses.Load(ctx))
	sink, _, err := s.d.Sinks.Create(ctx, p, in, "")
	require.NoError(t, err)
	require.NoError(t, s.d.Jobs.Start(ctx))
	t.Cleanup(func() { _ = s.d.Jobs.Stop(context.Background()) })
	_, err = s.d.Jobs.Insert(ctx, export.ExportArgs{Org: p.OrgID, SinkID: sink.ID}, nil)
	require.NoError(t, err)
	select {
	case n := <-delivered:
		assert.Positive(t, n)
	case <-time.After(30 * time.Second):
		t.Fatal("the export job did not deliver through the module kind")
	}
}

// A querylog.ingest run ends before River could rescue it as stuck: a
// rescued run next to the first could insert its rows twice (s24r4 M1).
func TestQuerylogIngestTimeoutBelowRescue(t *testing.T) {
	w := session.NewQuerylogWorker(nil, nil, nil, nil)
	assert.Less(t, cmp.Or(w.Timeout(&river.Job[session.QuerylogIngestArgs]{}), river.JobTimeoutDefault), jobs.RescueStuckJobsAfter)
}

// bootstrap (also for werbot migrate) creates the monthly partitions from
// the current month through three ahead (Ruling C19).
func TestBootstrapEnsuresPartitions(t *testing.T) {
	pool, url := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	last := func(parent string) string {
		var name string
		require.NoError(t, sys.QueryRow(ctx, `SELECT $1 || '_' || to_char((now() AT TIME ZONE 'UTC') + interval '3 months', 'YYYYMM')`,
			parent).Scan(&name))
		return name
	}
	exists := func(name string) bool {
		var ok bool
		require.NoError(t, sys.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&ok))
		return ok
	}
	for _, parent := range []string{"audit_event", "query_event"} {
		_, err := dbtest.OwnerPool(t, pool).Exec(ctx, "DROP TABLE "+last(parent))
		require.NoError(t, err)
	}
	_, err := bootstrap(ctx, url, nil, nil)
	require.NoError(t, err)
	for _, parent := range []string{"audit_event", "query_event"} {
		assert.True(t, exists(last(parent)), parent)
	}
}

// A querylog chunk accepted through the tunnel adapters becomes query_event
// rows: newServices wires the jobs inserter and the querylog.ingest worker.
func TestQuerylogIngestWired(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	f := dbtest.Seed(t, s.pool)
	ctx := context.Background()
	_, err := s.sys.Exec(ctx, "UPDATE resource SET type = 'postgres' WHERE id = $1", f.ResourceID)
	require.NoError(t, err)
	d := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	id, err := d.Sessions.Start(ctx, tunnel.SessionStart{OrgID: f.OrgID, GatewayID: f.GatewayID, InstanceID: f.InstanceID,
		UserID: f.MemberID, ResourceID: f.ResourceID, ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "stream", DBName: "app"})
	require.NoError(t, err)
	require.NoError(t, d.Recordings.Begin(ctx, f.OrgID, id))

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err = zw.Write([]byte(`{"t":0.5,"kind":"query","sql":"SELECT 1","db":"app"}` + "\n"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, d.Recordings.IngestChunk(ctx, f.OrgID, f.InstanceID, id, 0, hashchain.Next(hashchain.Genesis(), gz.Bytes()), gz.Bytes()))

	require.NoError(t, s.d.Jobs.Start(ctx))
	t.Cleanup(func() { _ = s.d.Jobs.Stop(context.Background()) })
	assert.Eventually(t, func() bool {
		var text string
		err := s.sys.QueryRow(ctx, "SELECT text FROM query_event WHERE session_id = $1", id).Scan(&text)
		return err == nil && text == "SELECT 1"
	}, 10*time.Second, 50*time.Millisecond)
}

// auditSinkCalls calls every AuditSinkService method with token; the ids
// name no sink.
func auditSinkCalls(base string) map[string]func(ctx context.Context, token string) error {
	c := werbotv1connect.NewAuditSinkServiceClient(http.DefaultClient, base)
	id := uuid.NewString()
	sink := &werbotv1.AuditSink{Name: "siem", Kind: "webhook", Format: "native", Categories: []string{"audit"},
		Config: &werbotv1.AuditSinkConfig{Url: "https://siem.example.com/hook"}}
	return map[string]func(ctx context.Context, token string) error{
		"List": func(ctx context.Context, tok string) error {
			_, err := c.List(ctx, withBearer(&werbotv1.AuditSinkServiceListRequest{}, tok))
			return err
		},
		"Create": func(ctx context.Context, tok string) error {
			_, err := c.Create(ctx, withBearer(&werbotv1.AuditSinkServiceCreateRequest{Sink: sink}, tok))
			return err
		},
		"Update": func(ctx context.Context, tok string) error {
			s := &werbotv1.AuditSink{Id: id, Name: sink.Name, Kind: sink.Kind, Format: sink.Format, Categories: sink.Categories, Config: sink.Config}
			_, err := c.Update(ctx, withBearer(&werbotv1.AuditSinkServiceUpdateRequest{Sink: s}, tok))
			return err
		},
		"Delete": func(ctx context.Context, tok string) error {
			_, err := c.Delete(ctx, withBearer(&werbotv1.AuditSinkServiceDeleteRequest{Id: id}, tok))
			return err
		},
		"Test": func(ctx context.Context, tok string) error {
			_, err := c.Test(ctx, withBearer(&werbotv1.AuditSinkServiceTestRequest{Id: id}, tok))
			return err
		},
		"Reset": func(ctx context.Context, tok string) error {
			_, err := c.Reset(ctx, withBearer(&werbotv1.AuditSinkServiceResetRequest{Id: id, From: timestamppb.Now()}, tok))
			return err
		},
		"ListSinkKinds": func(ctx context.Context, tok string) error {
			_, err := c.ListSinkKinds(ctx, withBearer(&werbotv1.AuditSinkServiceListSinkKindsRequest{}, tok))
			return err
		},
	}
}

// Served, a run token is refused on every AuditSinkService method
// (preflight §7 item 40).
func TestAuditSinkAgentTokenDenied(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	run := r.runToken(t, "claude")
	calls := auditSinkCalls(r.base)
	require.Len(t, calls, 7)
	for name, call := range calls {
		assertDenied(t, call(ctx, run), "not allowed for agent tokens", name)
	}
}

// Served, an admin with a factor and no recent second factor is refused
// Create, Update, Delete and Reset; List, ListSinkKinds and Test pass the gate (preflight
// §7 item 41).
func TestAuditSinkRequiresFreshMFA(t *testing.T) {
	r := startAgentRig(t)
	ctx := context.Background()
	// enrolled through the CLI token: an enrollment in the browser would make that session fresh
	enrollTOTP(t, newMFAClients(&http.Client{Transport: headerTransport{"Authorization", "Bearer " + r.token}}, r.base))
	calls := auditSinkCalls(r.base)
	for _, name := range []string{"Create", "Update", "Delete", "Reset"} {
		assertDenied(t, calls[name](ctx, r.token), "mfa required", name)
	}
	require.NoError(t, calls["List"](ctx, r.token), "List")
	require.NoError(t, calls["ListSinkKinds"](ctx, r.token), "ListSinkKinds")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(calls["Test"](ctx, r.token)), "Test reaches the handler")
}
