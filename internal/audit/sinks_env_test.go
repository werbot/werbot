package audit_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// sinkEnv is two organizations, the sink API and an export deps over the
// same database and keys.
type sinkEnv struct {
	pool  *pgxpool.Pool
	sys   *pgxpool.Pool // werbot_system: test SQL
	a, b  dbtest.Fixture
	box   *secretbox.Box // the installation key
	keys  *orgkey.Keys
	sinks *audit.Sinks
	deps  export.Deps
	logs  *bytes.Buffer
}

func newSinkEnv(t *testing.T) sinkEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	logs := &bytes.Buffer{}
	formats := audit.Formats("test")
	return sinkEnv{pool: pool, sys: dbtest.SystemPool(t, pool), a: dbtest.Seed(t, pool), b: dbtest.Seed(t, pool), box: box, keys: keys, logs: logs,
		sinks: audit.NewSinks(pool, keys, formats, export.NewRegistry(export.CoreKinds()...), nil),
		deps:  export.Deps{Pool: pool, Keys: keys, Formats: formats, Logger: slog.New(slog.NewTextHandler(logs, nil))}}
}

func (e sinkEnv) admin() principal.Principal { return e.a.Principal(e.a.AdminID) }

// webhook is a native webhook sink of the audit category to url.
func webhook(name, url string) audit.Sink {
	return audit.Sink{Name: name, Kind: "webhook", Format: "native", Categories: []string{"audit"},
		Config: export.Config{URL: url}, Enabled: true}
}

// create creates in for the admin of org a with secret.
func (e sinkEnv) create(t *testing.T, in audit.Sink, secret string) (audit.Sink, string) {
	t.Helper()
	s, generated, err := e.sinks.Create(t.Context(), e.admin(), in, secret)
	require.NoError(t, err)
	return s, generated
}

// event writes one audit event of org a and returns its id.
func (e sinkEnv) event(t *testing.T, action string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, dbx.InOrg(t.Context(), e.pool, e.a.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		if err := auditlog.Write(t.Context(), tx, auditlog.Event{OrgID: &e.a.OrgID, ActorKind: "system", Action: action}); err != nil {
			return err
		}
		return tx.QueryRow(t.Context(), "SELECT id FROM audit_event WHERE org_id = $1 ORDER BY id DESC LIMIT 1", e.a.OrgID).Scan(&id)
	}))
	return id
}

// backdate moves event id to at, creating at's month partition first.
func (e sinkEnv) backdate(t *testing.T, id uuid.UUID, at time.Time) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), "SELECT werbot_month_partitions('audit_event', $1, $1)", at)
	require.NoError(t, err)
	_, err = e.sys.Exec(t.Context(), "UPDATE audit_event SET created_at = $1 WHERE id = $2", at, id)
	require.NoError(t, err)
}

// query writes one query event of org a at created and returns its xid.
func (e sinkEnv) query(t *testing.T, created time.Time) uint64 {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), "SELECT werbot_month_partitions('query_event', $1, $1)", created)
	require.NoError(t, err)
	var xid uint64
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, $2, $3, 'query', $3) RETURNING xid",
		e.a.OrgID, uuid.New(), created).Scan(&xid))
	return xid
}

// runUntil runs the export of sink id until r has received want: an open
// transaction of a parallel test holds the xmin bound back.
func (e sinkEnv) runUntil(t *testing.T, id uuid.UUID, r *receiver, want uuid.UUID) {
	t.Helper()
	require.Eventually(t, func() bool {
		require.NoError(t, export.Run(t.Context(), e.deps, e.a.OrgID, id))
		return r.delivered(want)
	}, 20*time.Second, 20*time.Millisecond)
}

// sinkRow is the stored delivery state of a sink.
type sinkRow struct {
	CursorXID, QueryCursorXID uint64
	CursorID, QueryCursorID   uuid.UUID
	Chain                     []byte
	Ciphertext                []byte
	KeyID                     *string
}

func (e sinkEnv) row(t *testing.T, id uuid.UUID) sinkRow {
	t.Helper()
	var r sinkRow
	require.NoError(t, e.sys.QueryRow(t.Context(),
		`SELECT cursor_xid, query_cursor_xid, cursor_id, query_cursor_id, chain_hash, secret_ciphertext, key_id
		 FROM audit_sink WHERE id = $1`, id).
		Scan(&r.CursorXID, &r.QueryCursorXID, &r.CursorID, &r.QueryCursorID, &r.Chain, &r.Ciphertext, &r.KeyID))
	return r
}

// plain opens the stored secret of sink id of org a, sealed with the key of a.
func (e sinkEnv) plain(t *testing.T, id uuid.UUID) []byte {
	t.Helper()
	r := e.row(t, id)
	require.NotNil(t, r.KeyID)
	require.Regexp(t, "^org:", *r.KeyID)
	plain, err := e.keys.Open(t.Context(), e.a.OrgID, r.Ciphertext, *r.KeyID)
	require.NoError(t, err)
	return plain
}

// secret is the stored secret of the core sink id of org a.
func (e sinkEnv) secret(t *testing.T, id uuid.UUID) export.Secret {
	t.Helper()
	var s export.Secret
	require.NoError(t, json.Unmarshal(e.plain(t, id), &s))
	return s
}

func (e sinkEnv) xmin(t *testing.T) uint64 {
	t.Helper()
	var x uint64
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT pg_snapshot_xmin(pg_current_snapshot())").Scan(&x))
	return x
}

// audits returns the data of org a's audit events of action, oldest first.
func (e sinkEnv) audits(t *testing.T, action string) []map[string]any {
	t.Helper()
	rows, err := e.sys.Query(t.Context(), "SELECT data FROM audit_event WHERE org_id = $1 AND action = $2 ORDER BY id", e.a.OrgID, action)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[map[string]any])
	require.NoError(t, err)
	return out
}

// delivery is one request a receiver got.
type delivery struct {
	header http.Header
	body   []byte
	events []struct {
		ID     uuid.UUID `json:"id"`
		Action string    `json:"action"`
	}
}

// receiver is a webhook receiver; it answers status and keeps every
// request. With hold set, a request waits for it to close (at most 5 s).
type receiver struct {
	srv     *httptest.Server
	status  atomic.Int32
	hold    chan struct{}
	arrived chan struct{}
	mu      sync.Mutex
	got     []delivery
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	r := &receiver{arrived: make(chan struct{}, 64)}
	r.status.Store(http.StatusOK)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		d := delivery{header: req.Header.Clone()}
		d.body, _ = io.ReadAll(req.Body)
		_ = json.Unmarshal(d.body, &d.events)
		r.mu.Lock()
		r.got = append(r.got, d)
		r.mu.Unlock()
		select {
		case r.arrived <- struct{}{}:
		default:
		}
		if r.hold != nil {
			select {
			case <-r.hold:
			case <-time.After(5 * time.Second):
			}
		}
		w.WriteHeader(int(r.status.Load()))
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) deliveries() []delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]delivery(nil), r.got...)
}

// delivered reports whether a request carried event id.
func (r *receiver) delivered(id uuid.UUID) bool {
	for _, d := range r.deliveries() {
		for _, ev := range d.events {
			if ev.ID == id {
				return true
			}
		}
	}
	return false
}
