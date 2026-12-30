package session_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// oneChunk finishes the recording of e with one chunk, for which a replay asks its
// store once.
func (e recEnv) oneChunk(t *testing.T) {
	t.Helper()
	gz, hashes := makeChunks(t, 1)
	e.ingestAll(t, gz, hashes)
	require.NoError(t, e.finish(t, 1, sumLen(gz), hashes[0]))
}

// anotherOrg is e for one more organization, which has a session of its own.
func anotherOrg(t *testing.T, e recEnv) recEnv {
	t.Helper()
	e.f = dbtest.Seed(t, e.pool)
	e.sid = e.f.StartSession(t, e.pool, e.f.MemberID)
	return e
}

// replayRoute is the replay route of one server for several organizations.
type replayRoute struct {
	h       http.Handler
	started sync.WaitGroup
}

func newReplayRoute(t *testing.T, e recEnv) *replayRoute {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /api/recordings/{file}", session.NewReplayHandler(session.New(e.pool), e.rec, slog.New(slog.DiscardHandler)))
	r := &replayRoute{h: mux}
	t.Cleanup(r.started.Wait)
	return r
}

// open starts the replay of e; its answer comes when it ends.
func (r *replayRoute) open(t *testing.T, e recEnv) <-chan *httptest.ResponseRecorder {
	t.Helper()
	answer := make(chan *httptest.ResponseRecorder, 1)
	req := request(context.WithoutCancel(t.Context()), e.as(e.f.OwnerID), castPath(e.sid))
	r.started.Go(func() {
		w := httptest.NewRecorder()
		r.h.ServeHTTP(w, req)
		answer <- w
	})
	return answer
}

func answered(t *testing.T, answer <-chan *httptest.ResponseRecorder, within time.Duration, msg string) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case w := <-answer:
		return w
	case <-time.After(within):
		t.Fatal("no answer in time: " + msg)
		return nil
	}
}

func served(t *testing.T, answer <-chan *httptest.ResponseRecorder, msg string) {
	t.Helper()
	w := answered(t, answer, 3*time.Second, msg)
	assert.Equal(t, http.StatusOK, w.Code, msg)
	assert.Equal(t, "chunk-0", w.Body.String(), msg)
}

func busy(t *testing.T, answer <-chan *httptest.ResponseRecorder, within time.Duration, msg string) {
	t.Helper()
	w := answered(t, answer, within, msg)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, msg)
	assert.Equal(t, "replay busy, try again\n", w.Body.String(), msg)
	assert.Equal(t, "5", w.Header().Get("Retry-After"), msg)
}

// TestReplayOwnBucketKeepsOthers: an own bucket that does not give its chunk back
// keeps the one place of its organization. A second replay there is refused; those
// of an organization with another own bucket and of one in the storage of the
// installation go on.
func TestReplayOwnBucketKeepsOthers(t *testing.T) {
	a, b, p, _ := twoOrgs(t)
	c := anotherOrg(t, a)
	slow := hangingBucket{recstore.NewFS(t.TempDir()), make(chan struct{}, 8), make(chan struct{})}
	p.own[a.f.OrgID], p.own[b.f.OrgID] = ownBucket{slow, bucketA}, ownBucket{recstore.NewFS(t.TempDir()), bucketB}
	for _, e := range []recEnv{a, b, c} {
		e.oneChunk(t)
	}
	route := newReplayRoute(t, a)
	release := sync.OnceFunc(func() { close(slow.release) })
	t.Cleanup(release) // before the replays are awaited

	first := route.open(t, a)
	<-slow.asked
	second := route.open(t, a)
	for range 5 { // more than there are places
		served(t, route.open(t, b), "another own bucket")
		served(t, route.open(t, c), "the storage of the installation")
	}
	busy(t, second, 10*time.Second, "the organization has one place")
	assert.Empty(t, slow.asked, "the refused replay asked nothing of the bucket")

	release()
	served(t, first, "the first replay")
	served(t, route.open(t, a), "its place is free again")
}

// slowInstall are places whose storage of the installation does not give chunks back
// until release.
type slowInstall struct {
	*places
	asked, release chan struct{}
}

func (s slowInstall) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	store, err := s.places.For(ctx, org, kind, enc)
	if install, ok := store.(*recstore.FS); ok {
		return hangingBucket{install, s.asked, s.release}, err
	}
	return store, err
}

// slowRoute is a replay route whose storage of the installation keeps every replay open
// until release. own has its recording in an own bucket, orgs have theirs there.
type slowRoute struct {
	*replayRoute
	own     recEnv
	orgs    [3]recEnv
	asked   chan struct{}
	release func()
}

func newSlowRoute(t *testing.T) slowRoute {
	t.Helper()
	a, b, p, _ := twoOrgs(t)
	p.own[a.f.OrgID] = ownBucket{recstore.NewFS(t.TempDir()), bucketA}
	slow := slowInstall{p, make(chan struct{}, 16), make(chan struct{})}
	a.rec = session.NewRecordings(a.pool, slow, a.keys, a.signer, nil, nil)
	b.rec = a.rec
	r := slowRoute{own: a, orgs: [3]recEnv{b, anotherOrg(t, a), anotherOrg(t, a)}, asked: slow.asked}
	for _, e := range append(r.orgs[:], a) {
		e.oneChunk(t)
	}
	r.replayRoute = newReplayRoute(t, a)
	r.release = sync.OnceFunc(func() { close(slow.release) })
	t.Cleanup(r.release) // before the replays are awaited
	return r
}

// hold opens n replays of e and returns when all of them have their places.
func (r slowRoute) hold(t *testing.T, e recEnv, n int) (open []<-chan *httptest.ResponseRecorder) {
	t.Helper()
	for range n {
		answer := r.open(t, e)
		select {
		case <-r.asked:
		case w := <-answer:
			require.Fail(t, "a replay has no place", "%d %s", w.Code, w.Body)
		case <-time.After(10 * time.Second):
			require.Fail(t, "a replay has no place in time")
		}
		open = append(open, answer)
	}
	return open
}

// TestReplayPlacesOfOrganization: an organization has four places for recordings in the
// storage of the installation. Its fifth replay waits and is refused, that of another
// organization runs meanwhile.
func TestReplayPlacesOfOrganization(t *testing.T) {
	r := newSlowRoute(t)
	full, other := r.orgs[0], r.orgs[1]
	open := r.hold(t, full, 4)
	fifth := r.open(t, full)
	open = append(open, r.hold(t, other, 1)...)
	assert.Empty(t, fifth, "the fifth one still waits")
	busy(t, fifth, 10*time.Second, "the fifth one of the organization")
	assert.Empty(t, r.asked, "the refused replay asked nothing of the storage")

	r.release()
	for _, answer := range open {
		served(t, answer, "one with a place")
	}
	served(t, r.open(t, full), "the places are free again")
}

// TestReplayPlacesOfServer: eight replays of recordings in the storage of the installation
// run at once; the next one is refused, also of an organization that has none. They take no
// place of an own bucket.
func TestReplayPlacesOfServer(t *testing.T) {
	r := newSlowRoute(t)
	open := append(r.hold(t, r.orgs[0], 4), r.hold(t, r.orgs[1], 4)...)
	ninth := r.open(t, r.orgs[2])
	served(t, r.open(t, r.own), "an own bucket")
	busy(t, ninth, 10*time.Second, "the ninth one of the server")
	assert.Empty(t, r.asked, "the refused replay asked nothing of the storage")

	r.release()
	for _, answer := range open {
		served(t, answer, "one of the eight")
	}
	served(t, r.open(t, r.orgs[2]), "the places are free again")
}

// panicking is a bucket whose Get panics while on.
type panicking struct {
	recstore.Bucket
	on *bool
}

func (p panicking) Get(ctx context.Context, org, sid uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	if *p.on {
		panic("broken")
	}
	return p.Bucket.Get(ctx, org, sid, seq, version)
}

// TestReplayPlaceAfterPanic: a replay that panics gives its place back, in the storage of
// the installation and in an own bucket.
func TestReplayPlaceAfterPanic(t *testing.T) {
	for name, own := range map[string]bool{"installation": false, "own bucket": true} {
		t.Run(name, func(t *testing.T) {
			e, _, p, install := twoOrgs(t)
			broken := false
			bucket := panicking{install, &broken}
			e.rec = session.NewRecordings(e.pool, session.StaticStores(bucket, "fs"), e.keys, e.signer, nil, nil)
			if own {
				p.own[e.f.OrgID] = ownBucket{bucket, bucketA}
				e.rec = session.NewRecordings(e.pool, p, e.keys, e.signer, nil, nil)
			}
			e.oneChunk(t)
			route := newReplayRoute(t, e)
			replay := func() int {
				w := httptest.NewRecorder()
				route.h.ServeHTTP(w, request(t.Context(), e.as(e.f.OwnerID), castPath(e.sid)))
				return w.Code
			}
			broken = true
			for range 9 { // more than there are places
				assert.PanicsWithValue(t, "broken", func() { replay() })
			}
			broken = false
			assert.Equal(t, http.StatusOK, replay())
		})
	}
}

// TestReplayWaitEndsWithRequest: a client that leaves while it waits for the place of
// its organization does not wait on, and the bucket is not asked.
func TestReplayWaitEndsWithRequest(t *testing.T) {
	a, _, p, _ := twoOrgs(t)
	slow := hangingBucket{recstore.NewFS(t.TempDir()), make(chan struct{}, 8), make(chan struct{})}
	p.own[a.f.OrgID] = ownBucket{slow, bucketA}
	a.oneChunk(t)
	route := newReplayRoute(t, a)
	release := sync.OnceFunc(func() { close(slow.release) })
	t.Cleanup(release)
	first := route.open(t, a)
	<-slow.asked

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	begin := time.Now()
	route.h.ServeHTTP(httptest.NewRecorder(), request(ctx, a.as(a.f.OwnerID), castPath(a.sid)))
	assert.Less(t, time.Since(begin), 3*time.Second)
	assert.Empty(t, slow.asked)
	release()
	served(t, first, "the first replay")
	served(t, route.open(t, a), "its place is free again")
}
