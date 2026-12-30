package session_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// memStore is a versioned in-memory RecordingStore and ObjectLocker: every
// Put adds a version "1", "2", …; it journals the Object Lock calls.
type memStore struct {
	mu        sync.Mutex
	next      int
	versions  map[string][]memVersion // key → versions, oldest first
	manifests int                     // PutManifest calls
	failPut   bool                    // PutManifest fails
	locks     []string                // "retain <key>@<version> <mode> <until>", "hold <key>@<version> <on>"
}

type memVersion struct {
	id   string
	body []byte
}

func newMemStore() *memStore { return &memStore{versions: map[string][]memVersion{}} }

func (m *memStore) put(key string, body []byte) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	id := strconv.Itoa(m.next)
	m.versions[key] = append(m.versions[key], memVersion{id, bytes.Clone(body)})
	return id
}

func (m *memStore) Key(orgID, sessionID uuid.UUID, seq int) string {
	return session.ChunkKey(orgID, sessionID, seq)
}

func (m *memStore) ManifestKey(orgID, sessionID uuid.UUID) string {
	return session.ManifestKey(orgID, sessionID)
}

func (m *memStore) Put(_ context.Context, orgID, sessionID uuid.UUID, seq int, gz []byte) (string, error) {
	return m.put(session.ChunkKey(orgID, sessionID, seq), gz), nil
}

func (m *memStore) PutManifest(_ context.Context, orgID, sessionID uuid.UUID, body []byte) (string, error) {
	m.mu.Lock()
	m.manifests++
	fail := m.failPut
	m.mu.Unlock()
	if fail {
		return "", fmt.Errorf("store down")
	}
	return m.put(session.ManifestKey(orgID, sessionID), body), nil
}

// object returns version v of key ("" the latest), or nil.
func (m *memStore) object(key, v string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	vs := m.versions[key]
	for i := len(vs) - 1; i >= 0; i-- {
		if v == "" || vs[i].id == v {
			return vs[i].body
		}
	}
	return nil
}

func (m *memStore) Get(_ context.Context, orgID, sessionID uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	key := session.ChunkKey(orgID, sessionID, seq)
	b := m.object(key, version)
	if b == nil {
		return nil, fmt.Errorf("%s@%s: %w", key, version, fs.ErrNotExist)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memStore) Delete(_ context.Context, _, _ uuid.UUID, objects []recordings.Object) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range objects {
		delete(m.versions, o.Key)
	}
	return nil
}

func (m *memStore) LockConfig(context.Context) (recordings.LockConfig, error) {
	return recordings.LockConfig{Enabled: true, DefaultMode: recordings.ModeGovernance, DefaultRetention: time.Hour}, nil
}

func (m *memStore) Retain(_ context.Context, o recordings.Object, mode string, until time.Time) error {
	m.journal(fmt.Sprintf("retain %s@%s %s %s", o.Key, o.Version, mode, until.UTC().Format(time.RFC3339)))
	return nil
}

func (m *memStore) LegalHold(_ context.Context, o recordings.Object, on bool) error {
	m.journal(fmt.Sprintf("hold %s@%s %t", o.Key, o.Version, on))
	return nil
}

func (m *memStore) LegalHoldOf(_ context.Context, o recordings.Object) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.locks, fmt.Sprintf("hold %s@%s true", o.Key, o.Version)), nil
}

func (m *memStore) journal(s string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.locks = append(m.locks, s)
}

func (m *memStore) manifestPuts() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.manifests
}

var _ session.ObjectLocker = (*memStore)(nil)

// fakeHook is a recordings.LockHook with fixed answers that counts calls.
type fakeHook struct {
	mu      sync.Mutex
	until   time.Time
	err     error
	held    bool
	heldErr error
	windows []recordings.Window
	got     []recordings.Recording // OnFinish arguments
	helds   int
}

func (h *fakeHook) OnFinish(_ context.Context, r recordings.Recording) (time.Time, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, r)
	return h.until, h.err
}

func (h *fakeHook) Held(context.Context, recordings.Recording) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.helds++
	return h.held, h.heldErr
}

func (h *fakeHook) HoldWindows(context.Context) ([]recordings.Window, error) {
	return h.windows, h.heldErr
}

func (h *fakeHook) finishes() []recordings.Recording {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]recordings.Recording(nil), h.got...)
}
