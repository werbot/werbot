package app

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// auditExportDir is the absolute directory of the stand of
// deploy/e2e/audit-export.yaml (make e2e-audit); empty skips the stand tests.
var auditExportDir = flag.String("audit-export", "", "absolute directory of the audit export stand, e.g. $PWD/deploy/e2e/audit-export")

// auditStand is werbot (server A, then B) on a fresh database with the
// three sinks of the stand, signed in as the owner.
type auditStand struct {
	dir   string
	pool  *pgxpool.Pool
	sys   *pgxpool.Pool // raw test SQL runs as werbot_system
	org   uuid.UUID
	web   *http.Client
	base  string
	stop  func() // the running server
	sinks []string
	out   string // where received files are copied
}

func startAuditStand(t *testing.T) *auditStand {
	t.Helper()
	if *auditExportDir == "" {
		t.Skip("no -audit-export: run make e2e-audit")
	}
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a := &auditStand{dir: *auditExportDir, pool: pool, sys: dbtest.SystemPool(t, pool), out: t.TempDir()}
	a.serve(t)
	a.web, _ = jarClient(t, http.DefaultTransport)
	ctx := context.Background()
	_, err := werbotv1connect.NewAuthServiceClient(a.web, a.base).Setup(ctx, connect.NewRequest(ownerSetup))
	require.NoError(t, err)
	require.NoError(t, sys.QueryRow(ctx, "SELECT id FROM organization").Scan(&a.org))

	ca := a.file(t, "ca.pem")
	all := []string{"audit", "sessions", "queries", "tool_calls"}
	for _, c := range []struct {
		sink   *werbotv1.AuditSink
		secret string
	}{
		{sink: &werbotv1.AuditSink{Name: "otlp", Kind: "otlp", Format: "ocsf", Config: &werbotv1.AuditSinkConfig{Url: "http://127.0.0.1:14318"}}},
		{sink: &werbotv1.AuditSink{Name: "otelcol-syslog", Kind: "syslog", Format: "ocsf",
			Config: &werbotv1.AuditSinkConfig{Address: "127.0.0.1:16514", Tls: true, CaPem: ca}},
			secret: a.file(t, "client.pem") + a.file(t, "client-key.pem")},
		{sink: &werbotv1.AuditSink{Name: "rsyslog", Kind: "syslog", Format: "cef",
			Config: &werbotv1.AuditSinkConfig{Address: "127.0.0.1:26514", Tls: true, CaPem: ca}}},
	} {
		c.sink.Categories, c.sink.Enabled = all, true
		res, err := a.sinkClient().Create(ctx, connect.NewRequest(&werbotv1.AuditSinkServiceCreateRequest{Sink: c.sink, Secret: c.secret}))
		require.NoError(t, err, c.sink.GetName())
		a.sinks = append(a.sinks, res.Msg.GetSink().GetId())
	}
	a.waitReady(t)
	return a
}

// serve starts a server on a.pool and makes it a's.
func (a *auditStand) serve(t *testing.T) {
	t.Helper()
	cfg := config.Config{HTTPAddr: freeAddr(t), Env: "development"}
	a.stop, a.base = startServe(t, cfg, a.pool, nil, nil, slog.New(slog.DiscardHandler)), "http://"+cfg.HTTPAddr
}

func (a *auditStand) sinkClient() werbotv1connect.AuditSinkServiceClient {
	return werbotv1connect.NewAuditSinkServiceClient(a.web, a.base)
}

// file is a file of the stand's tls directory.
func (a *auditStand) file(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(a.dir, "tls", name)) //nolint:gosec // the stand directory of -audit-export
	require.NoError(t, err)
	return string(b)
}

// compose runs docker compose on the stand.
func (a *auditStand) compose(t *testing.T, args ...string) error {
	t.Helper()
	args = append([]string{"compose", "-p", "werbot-audit-export", "-f", filepath.Clean(a.dir) + ".yaml"}, args...)
	// not t.Context(): compose also runs in Cleanup
	out, err := exec.CommandContext(context.Background(), "docker", args...).CombinedOutput() //nolint:gosec // the stand of -audit-export
	if err != nil {
		t.Logf("docker %v: %s", args, out)
	}
	return err
}

// received copies /out/name of service out of the stand and returns its
// lines; none before the receiver wrote the file.
func (a *auditStand) received(t *testing.T, service, name string) []string {
	t.Helper()
	dst := filepath.Join(a.out, name)
	if err := a.compose(t, "cp", service+":/out/"+name, dst); err != nil {
		return nil
	}
	f, err := os.Open(dst) //nolint:gosec // test temp dir
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	require.NoError(t, sc.Err())
	return lines
}

// load writes n audit events of a.org after the sinks exist: every tenth a
// team created through the API, the others with auditlog.Write, 50 per
// transaction. It returns their ids ordered by (xid, id).
func (a *auditStand) load(t *testing.T, n int) []string {
	t.Helper()
	ctx := context.Background()
	var mark time.Time
	require.NoError(t, a.sys.QueryRow(ctx, "SELECT now()").Scan(&mark))
	teams := werbotv1connect.NewTeamServiceClient(a.web, a.base)
	for i := range n / 10 {
		_, err := teams.CreateTeam(ctx, connect.NewRequest(&werbotv1.CreateTeamRequest{Name: "team-" + strconv.Itoa(i) + "-" + uuid.NewString()[:8]}))
		require.NoError(t, err)
	}
	for left := n - n/10; left > 0; left -= 50 {
		require.NoError(t, dbx.InOrg(ctx, a.pool, a.org, uuid.Nil, func(tx pgx.Tx) error {
			for i := range min(left, 50) {
				if err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &a.org, ActorKind: "system", Action: "e2e.event",
					TargetType: "organization", TargetID: a.org.String(), Data: map[string]any{"i": i}}); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	rows, err := a.sys.Query(ctx, "SELECT id::text FROM audit_event WHERE org_id = $1 AND created_at >= $2 ORDER BY xid, id", a.org, mark)
	require.NoError(t, err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Len(t, ids, n)
	return ids
}

// ocsfUID is metadata.uid and class_uid of an OCSF event.
func ocsfUID(t *testing.T, body string) (uid string, class int) {
	t.Helper()
	var e struct {
		ClassUID int `json:"class_uid"`
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &e), body)
	return e.Metadata.UID, e.ClassUID
}

// ocsfClassNames are the classes of the events load writes.
var ocsfClassNames = map[int]string{6003: "api_activity", 3006: "group_management"}

// otlpRecord is a log record of the Collector's file exporter.
type otlpRecord struct {
	EventName string `json:"eventName"`
	Body      struct {
		StringValue string `json:"stringValue"`
	} `json:"body"`
	Attributes []struct {
		Key   string `json:"key"`
		Value struct {
			StringValue string `json:"stringValue"`
		} `json:"value"`
	} `json:"attributes"`
}

// otlpRecords are the log records of the file exporter lines; the last
// line may be still being written.
func otlpRecords(t *testing.T, lines []string) []otlpRecord {
	t.Helper()
	var out []otlpRecord
	for i, l := range lines {
		var d struct {
			ResourceLogs []struct {
				ScopeLogs []struct {
					LogRecords []otlpRecord `json:"logRecords"`
				} `json:"scopeLogs"`
			} `json:"resourceLogs"`
		}
		if err := json.Unmarshal([]byte(l), &d); err != nil {
			require.Equal(t, len(lines)-1, i, "a whole line is JSON")
			break
		}
		for _, r := range d.ResourceLogs {
			for _, s := range r.ScopeLogs {
				out = append(out, s.LogRecords...)
			}
		}
	}
	return out
}

// otlpUIDs are the event ids the OTLP sink delivered, in file order; the
// record's event name is the OCSF class name.
func otlpUIDs(t *testing.T, lines []string) []string {
	t.Helper()
	var uids []string
	for _, r := range otlpRecords(t, lines) {
		uid, class := ocsfUID(t, r.Body.StringValue)
		if name, ok := ocsfClassNames[class]; ok {
			require.Equal(t, name, r.EventName, uid)
		}
		uids = append(uids, uid)
	}
	return uids
}

// syslogUIDs are the event ids in the message attribute the Collector's
// syslog receiver parsed.
func syslogUIDs(t *testing.T, lines []string) []string {
	t.Helper()
	var uids []string
	for _, r := range otlpRecords(t, lines) {
		for _, a := range r.Attributes {
			if a.Key == "message" {
				uid, _ := ocsfUID(t, a.Value.StringValue)
				uids = append(uids, uid)
			}
		}
	}
	return uids
}

var externalID = regexp.MustCompile(`externalId=([0-9a-f-]{36})`)

// rsyslogUIDs are the CEF externalId values rsyslog wrote.
func rsyslogUIDs(lines []string) []string {
	var uids []string
	for _, l := range lines {
		if m := externalID.FindStringSubmatch(l); m != nil {
			uids = append(uids, m[1])
		}
	}
	return uids
}
