package session_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// bucketA and bucketB are recording.store of two own buckets.
const (
	bucketA = "org:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bucketB = "org:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// ownBucket is an own bucket and its recording.store.
type ownBucket struct {
	recstore.Bucket
	kind string
}

// places are Stores as production has them over one directory: a plain
// recording without a prefix, a sealed one under orgs/, and for the
// organizations in own a bucket of their own.
type places struct {
	session.Stores
	mu       sync.Mutex
	own      map[uuid.UUID]ownBucket
	held     int // places taken now
	taken    int
	fail     error  // answer of the call named by failing
	failing  string // "Acquire", "Current" or "For"
	deadline []bool // whether each request to an own bucket had one
	opened   []bool // whether each For of an own bucket had one
}

func newPlaces(t *testing.T) (p *places, install *recstore.FS) {
	t.Helper()
	install = recstore.NewFS(t.TempDir())
	return &places{Stores: session.StaticStores(install, "fs"), own: map[uuid.UUID]ownBucket{}}, install
}

func (p *places) failed(call string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failing != call {
		return nil
	}
	return p.fail
}

func (p *places) For(ctx context.Context, org uuid.UUID, kind string, enc int16) (session.RecordingStore, error) {
	if err := p.failed("For"); err != nil {
		return nil, err
	}
	s, err := p.Stores.For(ctx, org, kind, enc)
	own := p.own[org]
	switch {
	case strings.HasPrefix(kind, "org:") && kind != own.kind:
		return nil, fmt.Errorf("the recording is in another bucket: %w", apperr.ErrUnavailable)
	case strings.HasPrefix(kind, "org:"):
		_, limited := ctx.Deadline()
		p.mu.Lock()
		defer p.mu.Unlock()
		p.opened = append(p.opened, limited)
		return watched{own, p}, nil
	case enc == 1:
		return s.(*recstore.FS).WithPrefix("orgs/"), err
	}
	return s, err
}

func (p *places) Current(_ context.Context, org uuid.UUID) (string, error) {
	if own, ok := p.own[org]; ok {
		return own.kind, p.failed("Current")
	}
	return "fs", p.failed("Current")
}

func (p *places) Acquire(context.Context, uuid.UUID) (func(), error) {
	if err := p.failed("Acquire"); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held++
	p.taken++
	return func() { p.mu.Lock(); defer p.mu.Unlock(); p.held-- }, nil
}

// watched notes for each request whether it had a limit and a place.
type watched struct {
	session.RecordingStore
	p *places
}

func (w watched) note(ctx context.Context) {
	_, limited := ctx.Deadline()
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	w.p.deadline = append(w.p.deadline, limited)
}

func (w watched) Put(ctx context.Context, org, sid uuid.UUID, seq int, b []byte) (string, error) {
	w.note(ctx)
	return w.RecordingStore.Put(ctx, org, sid, seq, b)
}

func (w watched) PutManifest(ctx context.Context, org, sid uuid.UUID, b []byte) (string, error) {
	w.note(ctx)
	return w.RecordingStore.PutManifest(ctx, org, sid, b)
}

func (w watched) Get(ctx context.Context, org, sid uuid.UUID, seq int, v string) (io.ReadCloser, error) {
	w.note(ctx)
	return w.RecordingStore.Get(ctx, org, sid, seq, v)
}
