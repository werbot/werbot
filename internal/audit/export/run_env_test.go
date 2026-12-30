package export

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// chainFormat stands in for OCSF (an import cycle keeps ocsf out of these
// tests): it chains the event ids, so checkChain can recompute the chain,
// and carries the event so bodies keep its size.
func chainFormat(n Native, chain *Chain) (Record, error) {
	prev := chain.Prev
	if len(prev) == 0 {
		prev = hashchain.Genesis()
	}
	h := hashchain.Next(prev, n.ID[:])
	chain.Prev, chain.PrevID = h, n.ID
	body, err := json.Marshal(map[string]any{"id": n.ID, "h": hex.EncodeToString(h), "event": n})
	return Record{ID: n.ID, Time: n.Time, Class: "chain", Severity: 1, Body: body}, err
}

// checkChain checks that bodies of chainFormat chain each event once, in
// order, from genesis, and that stored is the last hash.
func checkChain(t *testing.T, bodies []json.RawMessage, stored []byte) {
	t.Helper()
	prev := hashchain.Genesis()
	for _, b := range bodies {
		var v struct {
			ID uuid.UUID `json:"id"`
			H  string    `json:"h"`
		}
		require.NoError(t, json.Unmarshal(b, &v))
		prev = hashchain.Next(prev, v.ID[:])
		require.Equal(t, hex.EncodeToString(prev), v.H, "chain broken at %s", v.ID)
	}
	assert.Equal(t, prev, stored, "the stored chain is the last delivered hash")
}

type runEnv struct {
	pool *pgxpool.Pool
	sys  *pgxpool.Pool // werbot_system: test SQL
	org  uuid.UUID
	box  *secretbox.Box // the installation key
	deps Deps
	logs *bytes.Buffer
}

func newRunEnv(t *testing.T) *runEnv {
	t.Helper()
	pool, _ := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{7}, 32), nil)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	logs := &bytes.Buffer{}
	return &runEnv{pool: pool, sys: dbtest.SystemPool(t, pool), org: dbtest.Org(t, pool), box: box, logs: logs, deps: Deps{
		Pool: pool, Keys: keys, Formats: map[string]Format{"native": FormatNative, "ocsf": chainFormat},
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	}}
}

// addSink inserts an enabled sink of e.org; its cursors start at the
// current snapshot, so it exports only events written after it.
func (e *runEnv) addSink(t *testing.T, kind, format string, cats []string, cfg Config, sec *Secret) uuid.UUID {
	t.Helper()
	rawCfg, err := json.Marshal(cfg)
	require.NoError(t, err)
	var ct []byte
	var kid *string
	if sec != nil {
		raw, err := json.Marshal(sec)
		require.NoError(t, err)
		c, k, err := e.deps.Keys.Seal(t.Context(), e.org, raw)
		require.NoError(t, err)
		ct, kid = c, &k
	}
	return e.insertSink(t, kind, format, cats, rawCfg, ct, kid)
}

func (e *runEnv) insertSink(t *testing.T, kind, format string, cats []string, cfg, ct []byte, kid *string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, e.sys.QueryRow(t.Context(),
		`INSERT INTO audit_sink (org_id, name, kind, format, categories, config, secret_ciphertext, key_id)
		 VALUES ($1, 's-' || left(md5(random()::text), 8), $2, $3, $4, $5, $6, $7) RETURNING id`,
		e.org, kind, format, cats, cfg, ct, kid).Scan(&id))
	return id
}

// webhookSink adds a webhook sink to h.
func (e *runEnv) webhookSink(t *testing.T, h *hook, format string, cats ...string) uuid.UUID {
	t.Helper()
	return e.addSink(t, "webhook", format, cmpCats(cats), Config{URL: h.srv.URL}, &Secret{Current: NewWebhookSecret()})
}

func cmpCats(cats []string) []string {
	if len(cats) == 0 {
		return []string{"audit", "sessions"}
	}
	return cats
}

func (e *runEnv) event(t *testing.T, action string) uuid.UUID {
	t.Helper()
	return e.events(t, auditlog.Event{Action: action})[0]
}

// events writes es in one transaction: they share an xid, so a parallel
// test's open transaction never lets Read see only some of them.
func (e *runEnv) events(t *testing.T, es ...auditlog.Event) []uuid.UUID {
	t.Helper()
	ids := make([]uuid.UUID, len(es))
	require.NoError(t, pgx.BeginFunc(t.Context(), e.sys, func(tx pgx.Tx) error {
		for i, ev := range es {
			ids[i], _ = writeEvent(t, tx, &e.org, ev)
		}
		return nil
	}))
	return ids
}

// acts is one event per action.
func acts(actions ...string) []auditlog.Event {
	out := make([]auditlog.Event, len(actions))
	for i, a := range actions {
		out[i] = auditlog.Event{Action: a}
	}
	return out
}

// sinkState is the delivery state of one sink.
type sinkState struct {
	CursorXID     uint64
	CursorID      uuid.UUID
	Chain         []byte
	ChainEvent    *uuid.UUID
	LastError     *string
	Success       *time.Time
	FailingSince  *time.Time
	AlertedAt     *time.Time
	Enabled       bool
	QueryCursorID uuid.UUID
}

func (e *runEnv) state(t *testing.T, id uuid.UUID) sinkState {
	t.Helper()
	var s sinkState
	require.NoError(t, e.sys.QueryRow(t.Context(),
		`SELECT cursor_xid, cursor_id, chain_hash, chain_event_id, last_error, last_success_at, failing_since, alerted_at,
		        enabled, query_cursor_id FROM audit_sink WHERE id = $1`, id).
		Scan(&s.CursorXID, &s.CursorID, &s.Chain, &s.ChainEvent, &s.LastError, &s.Success, &s.FailingSince, &s.AlertedAt,
			&s.Enabled, &s.QueryCursorID))
	return s
}

// runUntil runs the sink until cond holds: an open transaction of a
// parallel test holds the xmin bound back, so one Run may deliver nothing.
// It returns the last Run's error.
func (e *runEnv) runUntil(t *testing.T, sink uuid.UUID, cond func(err error) bool) error {
	t.Helper()
	var err error
	require.Eventually(t, func() bool {
		err = Run(t.Context(), e.deps, e.org, sink)
		return cond(err)
	}, 20*time.Second, 20*time.Millisecond)
	return err
}

// hook is a webhook receiver; it answers status and records every batch.
type hook struct {
	srv     *httptest.Server
	status  atomic.Int32
	reject  atomic.Value  // string: a batch holding an event of this category gets 500
	hold    chan struct{} // when set, a request waits for it to close, at most 2 s
	arrived chan struct{} // gets one value per request
	mu      sync.Mutex
	batches [][]uuid.UUID
	bodies  []json.RawMessage
	ids     []string // webhook-id headers
}

func newHook(t *testing.T) *hook {
	t.Helper()
	h := &hook{arrived: make(chan struct{}, 64)}
	h.status.Store(http.StatusOK)
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hook) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var items []json.RawMessage
	_ = json.Unmarshal(raw, &items)
	batch := make([]uuid.UUID, len(items))
	status := int(h.status.Load())
	reject, _ := h.reject.Load().(string)
	for i, it := range items {
		var v struct {
			ID       uuid.UUID `json:"id"`
			Category string    `json:"category"`
		}
		_ = json.Unmarshal(it, &v)
		batch[i] = v.ID
		if reject != "" && v.Category == reject {
			status = http.StatusInternalServerError
		}
	}
	h.mu.Lock()
	h.batches = append(h.batches, batch)
	h.bodies = append(h.bodies, items...)
	h.ids = append(h.ids, r.Header.Get("webhook-id"))
	h.mu.Unlock()
	select {
	case h.arrived <- struct{}{}:
	default:
	}
	if h.hold != nil {
		select {
		case <-h.hold:
		case <-time.After(2 * time.Second):
		}
	}
	w.WriteHeader(status)
}

// got returns the batches received so far.
func (h *hook) got() [][]uuid.UUID {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.batches)
}

// all returns every delivered id in delivery order.
func (h *hook) all() []uuid.UUID {
	return slices.Concat(h.got()...)
}

// take returns and forgets everything received so far.
func (h *hook) take() (batches [][]uuid.UUID, bodies []json.RawMessage, ids []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	batches, bodies, ids = h.batches, h.bodies, h.ids
	h.batches, h.bodies, h.ids = nil, nil, nil
	return batches, bodies, ids
}

func lens(bs [][]uuid.UUID) []int {
	out := make([]int, len(bs))
	for i, b := range bs {
		out[i] = len(b)
	}
	return out
}
