package recorder

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// DefaultSpoolLimit is how many unsent chunk bytes one session may keep in the spool.
const DefaultSpoolLimit = 64 << 20

// ErrSpoolFull is an Append over the session's spool limit.
var ErrSpoolFull = errors.New("recorder: session spool limit exceeded")

// errRejected is an Append to a session whose recording the server refused.
var errRejected = errors.New("recorder: the server refused this session's recording")

// Manifest closes a recording on the server.
type Manifest struct {
	SessionID uuid.UUID
	Chunks    int
	Bytes     int64
	FinalHash []byte
}

// Uploader delivers the spool to the server; the gateway tunnel client implements it.
type Uploader interface {
	UploadChunk(ctx context.Context, sessionID uuid.UUID, seq int, hash, gz []byte) error
	EndSession(ctx context.Context, sessionID uuid.UUID, reason string, c *gatewayv1.SessionCounters, r *SessionResult) error // a repeat returns nil; nil c keeps the stored counters
	FinishRecording(ctx context.Context, m Manifest) error
	ModuleCall(ctx context.Context, method string, req []byte) ([]byte, error) // delivers a report; the answer is dropped
}

// SpoolOptions tune a Spool.
type SpoolOptions struct {
	Limit              int64             // unsent bytes per session; 0 → DefaultSpoolLimit
	Max                int64             // unsent bytes of all, from which on the gateway takes no new session; Wait leaves room below it; 0 → none
	RetryMin, RetryMax time.Duration     // pause after a failed upload (doubling, jittered, at most RetryMax); 0 → 1s and 30s
	Gauge              *metrics.Gauge    // set to Total() on every change; nil → none
	Metrics            *metrics.Registry // werbot_gateway_reports_rejected_total; nil → none
}

const (
	hashLen     = 32
	maxWrites   = 64 // to the disk at once: the file system joins their fsyncs
	rejectedDir = "rejected"
	stateFile   = "state.json"
	endFile     = "end.json"
	chunkExt    = ".chunk"
	tmpExt      = ".tmp"
)

// state is a session's state.json: the totals of every chunk appended so far.
type state struct {
	Chunks    int    `json:"chunks"`
	Bytes     int64  `json:"bytes"`
	FinalHash string `json:"final_hash"` // hex
}

// session is the in-memory view of one session directory.
type session struct {
	st      state
	stored  bool          // a chunk is on the disk
	closed  bool          // no more chunks; not on the disk: restore counts every session as closed
	saved   int           // Chunks of the state.json on the disk
	sent    int           // lowest seq not uploaded yet
	pending int64         // gz bytes of the unsent chunks, also of those being written
	writing int           // writes in progress
	made    atomic.Bool   // the directory is on the disk
	since   time.Time     // when the oldest of an unbroken row of unsent chunks came
	failing time.Time     // the first failure of its own upload since a chunk got through; zero: none
	missed  bool          // its last chunk found no server: it comes after the others
	moved   chan struct{} // ends when a session that waits has to look again; nil: none waits
}

// Spool keeps recording chunks, session ends and module reports on disk until
// Run delivers them: <dir>/<session>/<seq %08d>.chunk (hash + gz), state.json
// and end.json; <dir>/reports/<seq %016d>.json.
type Spool struct {
	root     *os.Root
	up       Uploader
	opts     SpoolOptions
	log      *slog.Logger
	wake     chan struct{} // any new work
	ended    chan struct{} // a new session end: overtakes an upload and cuts a retry pause short
	reported chan struct{} // a new report: overtakes an upload
	total    atomic.Int64
	// writeFailed: the last write or mkdir failed (disk full or not writable);
	// read on every Pipeline.Open
	writeFailed atomic.Bool
	probing     sync.Mutex           // Writable: one try at a time, they share a file
	stopping    atomic.Bool          // Drain ran: no more state.json
	shut        atomic.Bool          // Shutdown ran: the directory may belong to a new Spool
	writes      chan struct{}        // a slot for each write to the disk in progress
	sync        func(*os.File) error // (*os.File).Sync; tests slow it down or fail it
	noWait      chan struct{}        // closed by endWaits: Wait returns at once
	endWaits    func()

	// mu covers the memory below, never an fsync: a write is counted under it, goes to
	// the disk outside (onDisk) and takes effect under it again.
	mu        sync.Mutex
	written   *sync.Cond // on mu: a session has one write less in progress
	lastWrite time.Time  // of a chunk or an end
	sessions  map[uuid.UUID]*session
	ends      map[uuid.UUID]sessionEnd // EndSession not delivered yet
	// ponytail: rejected is kept for the process lifetime (16 bytes per refused
	// session, rare); prune it once the spool learns of a session's Recording.Close.
	rejected    map[uuid.UUID]struct{} // refused sessions: their later chunks fail
	reports     []spooledReport        // reports/ not delivered yet, oldest first
	reportSeq   int64                  // the seq of the next report
	reportFails int                    // consecutive retries that failed the first report; Run only
	answer      time.Time              // when the server last took a call
	down        time.Time              // when a call first found no server since a chunk got through; zero: none did
	away        bool                   // the last call found the server out of reach
	// of Run only: what failed is tried again at retry, pause after the last try
	retry time.Time
	pause time.Duration
}

// errShutdown is a write to a spool after Shutdown.
var errShutdown = errors.New("recorder: spool is shut down")

// OpenSpool opens (or creates) the spool in dir and restores what an earlier
// process left there; every restored session counts as closed.
func OpenSpool(dir string, up Uploader, opts SpoolOptions, logger *slog.Logger) (*Spool, error) {
	if opts.Limit == 0 {
		opts.Limit = DefaultSpoolLimit
	}
	if opts.RetryMin == 0 {
		opts.RetryMin = time.Second
	}
	if opts.Max == 0 {
		opts.Max = math.MaxInt64
	}
	if opts.RetryMax == 0 {
		opts.RetryMax = 30 * time.Second
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("spool: %w", err)
	}
	s := &Spool{root: root, up: up, opts: opts, log: logger, wake: make(chan struct{}, 1), ended: make(chan struct{}, 1), reported: make(chan struct{}, 1),
		writes: make(chan struct{}, maxWrites), sync: (*os.File).Sync, noWait: make(chan struct{}),
		sessions: map[uuid.UUID]*session{}, ends: map[uuid.UUID]sessionEnd{}, rejected: map[uuid.UUID]struct{}{}}
	s.written = sync.NewCond(&s.mu)
	s.endWaits = sync.OnceFunc(func() { close(s.noWait) })
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("spool: %w", err)
	}
	for _, e := range entries {
		id, err := uuid.Parse(e.Name())
		if !e.IsDir() || err != nil || id.String() != e.Name() {
			continue // rejected/ and anything else
		}
		if err := s.restore(id); err != nil {
			s.reject(id, err) // one unreadable session must not stop the gateway
		}
	}
	s.restoreReports()
	s.addTotal(0)
	return s, nil
}

// Append stores chunk seq of a session; it does not retain hash or gz. The chunks of
// one session come one after the other, those of different sessions also at once.
func (s *Spool) Append(sessionID uuid.UUID, seq int, hash, gz []byte) error {
	n := int64(len(gz))
	ss, st, err := s.beginChunk(sessionID, seq, n)
	if err != nil {
		return err
	}
	st.Chunks, st.Bytes, st.FinalHash = seq+1, st.Bytes+n, hex.EncodeToString(hash)
	saved := false
	err = s.inSession(sessionID, ss, func() error {
		if err := s.create(chunkName(sessionID, seq), hash, gz); err != nil || s.stopping.Load() {
			return err
		}
		saved = true
		return s.writeState(sessionID, st) // when it fails the chunk file stays: restore counts a chunk the state lacks, while deleting it could lose the chain
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.endWrite(sessionID, ss)
	if _, ok := s.rejected[sessionID]; ok && err == nil {
		err = errRejected
	}
	if err != nil {
		ss.pending -= n
		s.addTotal(-n)
		return err
	}
	ss.st, ss.stored = st, true
	if saved {
		ss.saved = st.Chunks
	}
	s.lastWrite = time.Now()
	s.notify()
	return nil
}

// beginChunk counts n bytes of chunk seq before they are on the disk, so the limit
// holds with any number of writes at once. It returns the state to go on from.
func (s *Spool) beginChunk(id uuid.UUID, seq int, n int64) (*session, state, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rejected[id]; ok {
		return nil, state{}, errRejected
	}
	var pending int64
	if ss := s.sessions[id]; ss != nil {
		pending = ss.pending
	}
	if pending+n > s.opts.Limit {
		return nil, state{}, ErrSpoolFull
	}
	ss := s.beginWrite(id, seq)
	if ss.pending == 0 {
		ss.since = time.Now()
	}
	ss.pending += n
	s.addTotal(n)
	return ss, ss.st, nil
}

// LastWrite is when a chunk or a session end last reached the disk.
func (s *Spool) LastWrite() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastWrite
}

// Drain is called when the gateway ends its sessions to stop. The time is short then, so
// a chunk no longer updates state.json: restore counts the chunks that it lacks. No session
// waits for its upload any more.
func (s *Spool) Drain() {
	s.stopping.Store(true)
	s.endWaits()
}

// Close marks the recording complete: Run finishes it once its chunks and end are
// delivered. It writes nothing: a restart counts every spooled session as closed.
func (s *Spool) Close(sessionID uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shut.Load() {
		return errShutdown
	}
	ss := s.sessions[sessionID]
	if ss == nil {
		return nil // nothing was recorded
	}
	ss.closed = true
	s.notify()
	return nil
}

// Shutdown closes the spool directory; later Append, Close and End fail. It waits for
// the writes in progress, so none reaches a new Spool in the directory. Run must have
// returned.
func (s *Spool) Shutdown() error {
	s.shut.Store(true)
	s.endWaits()
	for range maxWrites {
		s.writes <- struct{}{}
	}
	err := s.root.Close()
	for range maxWrites {
		<-s.writes // those that still wait for a slot get errShutdown
	}
	return err
}

// Pending is the unsent gz bytes of a session.
func (s *Spool) Pending(sessionID uuid.UUID) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[sessionID]; ss != nil {
		return ss.pending
	}
	return 0
}

// Total is the unsent gz bytes of all sessions and the bytes of the unsent
// reports, spool/rejected excluded.
func (s *Spool) Total() int64 { return s.total.Load() }

func (s *Spool) addTotal(d int64) {
	v := s.total.Add(d)
	if s.opts.Gauge != nil {
		s.opts.Gauge.Set(v)
	}
}

func (s *Spool) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func sortedKeys[V any](m map[uuid.UUID]V) []uuid.UUID {
	return slices.SortedFunc(maps.Keys(m), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
}
