package session_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// lockable are places whose own buckets can also lock objects, as S3 does. Every
// request to one is noted, a deletion and a lock too, with whether it had the
// limit of one request: a longer one, of a turn say, does not count.
type lockable struct{ *places }

func (l lockable) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	s, err := l.places.For(ctx, org, kind, enc)
	if w, ok := s.(watched); ok {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.opened[len(l.opened)-1] = hasRequestLimit(ctx)
		return lockableBucket{w, w.RecordingStore.(ownBucket).Bucket.(session.ObjectLocker)}, nil
	}
	return s, err
}

type lockableBucket struct {
	watched
	lock session.ObjectLocker
}

func hasRequestLimit(ctx context.Context) bool {
	at, ok := ctx.Deadline()
	return ok && time.Until(at) <= 5*time.Second
}

func (b lockableBucket) note(ctx context.Context) {
	b.p.mu.Lock()
	defer b.p.mu.Unlock()
	b.p.deadline = append(b.p.deadline, hasRequestLimit(ctx))
}

func (b lockableBucket) Delete(ctx context.Context, org, sid uuid.UUID, objects []recordings.Object) error {
	b.note(ctx)
	return b.watched.Delete(ctx, org, sid, objects)
}

func (b lockableBucket) LockConfig(ctx context.Context) (recordings.LockConfig, error) {
	b.note(ctx)
	return b.lock.LockConfig(ctx)
}

func (b lockableBucket) Retain(ctx context.Context, o recordings.Object, mode string, until time.Time) error {
	b.note(ctx)
	return b.lock.Retain(ctx, o, mode, until)
}

func (b lockableBucket) LegalHold(ctx context.Context, o recordings.Object, on bool) error {
	b.note(ctx)
	return b.lock.LegalHold(ctx, o, on)
}

func (b lockableBucket) LegalHoldOf(ctx context.Context, o recordings.Object) (bool, error) {
	b.note(ctx)
	return b.lock.LegalHoldOf(ctx, o)
}

// fakeBucket is an own bucket of kind under the prefix pre/.
func fakeBucket(t *testing.T, kind string) (ownBucket, *fakes3.Server) {
	t.Helper()
	f := fakes3.New(t)
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{Endpoint: f.URL, Bucket: fakes3.Bucket, Region: "us-east-1", AccessKey: "k", SecretKey: "s"}, &http.Client{}, nil)
	require.NoError(t, err)
	return ownBucket{s.WithPrefix("pre/"), kind}, f
}

// twoBuckets are two organizations with a bucket each.
func twoBuckets(t *testing.T) (a, b recEnv, p lockable, ofA, ofB *fakes3.Server) {
	t.Helper()
	a, b, places, _ := twoOrgs(t)
	p = lockable{places}
	p.own[a.f.OrgID], ofA = fakeBucket(t, bucketA)
	p.own[b.f.OrgID], ofB = fakeBucket(t, bucketB)
	a.rec = session.NewRecordings(a.pool, p, a.keys, a.signer, nil, nil)
	b.rec = a.rec
	return a, b, p, ofA, ofB
}

// keep1Day makes every recording of e due whose session ended a day ago.
func (e recEnv) keep1Day(t *testing.T) {
	t.Helper()
	e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e.f.OrgID)
}

// old adds a finished recording of e whose session ended ago: one chunk and the
// manifest in the store of kind, sealed (enc 1) or as v1.2.0 made it (enc 0).
func (e recEnv) old(t *testing.T, stores session.Stores, kind string, enc int16, ago string) recEnv {
	t.Helper()
	e.sid = e.f.StartSession(t, e.pool, e.f.MemberID)
	e.exec(t, "UPDATE session SET ended_at = now() - $2::interval, end_reason = 'closed' WHERE id = $1", e.sid, ago)
	s, err := stores.For(t.Context(), e.f.OrgID, kind, enc)
	require.NoError(t, err)
	chunk, err := s.Put(t.Context(), e.f.OrgID, e.sid, 0, []byte("x"))
	require.NoError(t, err)
	manifest, err := s.PutManifest(t.Context(), e.f.OrgID, e.sid, []byte("m"))
	require.NoError(t, err)
	var key *string
	if enc == 1 {
		_, id, err := e.keys.AEAD(t.Context(), e.f.OrgID, orgkey.PurposeRecording, e.sid)
		require.NoError(t, err)
		key = &id
	}
	e.exec(t, `INSERT INTO recording (session_id, org_id, store, enc_version, enc_key, chunks, chunk_versions, manifest_version, manifest_signature)
		VALUES ($1, $2, $3, $4, $5, 1, ARRAY[$6], $7, $8)`, e.sid, e.f.OrgID, kind, enc, key, chunk, manifest, make([]byte, 64))
	return e
}

// oldMany adds n recordings of e in the store of kind without objects, whose
// sessions ended before those of old "2 days".
func (e recEnv) oldMany(t *testing.T, kind string, n int) {
	t.Helper()
	_, key, err := e.keys.AEAD(t.Context(), e.f.OrgID, orgkey.PurposeRecording, e.sid)
	require.NoError(t, err)
	e.exec(t, `WITH s AS (
		INSERT INTO session (org_id, client_ip, kind, ended_at, end_reason)
		SELECT $1, '10.0.0.1', 'terminal', now() - interval '9 days' + make_interval(secs => g), 'closed'
		FROM generate_series(1, $2) g RETURNING id, org_id)
		INSERT INTO recording (session_id, org_id, store, enc_version, enc_key) SELECT id, org_id, $3, 1, $4 FROM s`, e.f.OrgID, n, kind, key)
}

// rows counts the recordings of e in the store of kind.
func (e recEnv) rows(t *testing.T, kind string) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM recording WHERE org_id = $1 AND store = $2", e.f.OrgID, kind).Scan(&n))
	return n
}

// objects counts the versions of e's recording in f, without delete markers.
func (e recEnv) objects(f *fakes3.Server) int {
	return f.Count("pre/" + e.f.OrgID.String() + "/" + e.sid.String() + "/")
}

// warnLines captures the default log and returns its warnings since the last call.
func warnLines(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(syncWriter{&mu, &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() (out []string) {
		mu.Lock()
		defer mu.Unlock()
		for line := range strings.Lines(buf.String()) {
			if strings.Contains(line, "level=WARN") {
				out = append(out, line)
			}
		}
		buf.Reset()
		return out
	}
}

// warnings is warnLines for those that name org.
func warnings(t *testing.T) func(org uuid.UUID) (n int, text string) {
	t.Helper()
	lines := warnLines(t)
	return func(org uuid.UUID) (n int, text string) {
		for _, line := range lines() {
			if strings.Contains(line, org.String()) {
				n, text = n+1, text+line
			}
		}
		return n, text
	}
}

type syncWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (w syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
