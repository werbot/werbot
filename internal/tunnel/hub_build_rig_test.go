package tunnel

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// buildPlan is what one build does after it has read the data.
type buildPlan struct {
	takes time.Duration // 0: it hangs until its context ends
	deaf  bool          // it does not notice the end of its context
	err   error
}

// buildRun is one build of an organization, in time since the start of the rig.
type buildRun struct{ start, end time.Duration }

// buildRig is a hub on a fake clock. It is the source of its snapshots: a build reads the
// data at its start and then does what plan says for the n-th build of the organization.
type buildRig struct {
	*fake
	hub    *Hub
	start  time.Time
	a, b   uuid.UUID
	plan   func(org uuid.UUID, n int) buildPlan
	data   map[uuid.UUID]string
	runs   map[uuid.UUID][]buildRun
	atOnce map[uuid.UUID]int // builds that run now
	most   map[uuid.UUID]int // the highest atOnce
	lock   sync.Mutex
	logs   syncBuffer
	reg    *metrics.Registry
}

// onBuildRig runs fn with a rig whose builds take a second.
func onBuildRig(t *testing.T, fn func(t *testing.T, r *buildRig)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		r := &buildRig{fake: newFake(), hub: NewHub(), start: time.Now(), a: uuid.New(), b: uuid.New(), data: map[uuid.UUID]string{},
			runs: map[uuid.UUID][]buildRun{}, atOnce: map[uuid.UUID]int{}, most: map[uuid.UUID]int{}, reg: metrics.NewRegistry()}
		r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{takes: time.Second} }
		d := r.deps()
		d.Snapshots, d.Logger, d.Metrics = r, slog.New(slog.NewTextHandler(&r.logs, nil)), r.reg
		New(d, r.hub)
		defer r.hub.Shutdown()
		fn(t, r)
	})
}

// stream opens a stream of a new gateway of org.
func (r *buildRig) stream(t *testing.T, org uuid.UUID) *stream {
	t.Helper()
	g := Gateway{ID: uuid.New(), InstanceID: uuid.New(), OrgID: org}
	r.with(func(f *fake) { f.instances[g.InstanceID] = g })
	s, err := r.hub.register(g, "serial")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (r *buildRig) now() time.Duration { return time.Since(r.start) }

// until waits for the moment at.
func (r *buildRig) until(at time.Duration) {
	time.Sleep(at - r.now())
	synctest.Wait()
}

// change commits data for org and then notifies the hub, as the database does.
func (r *buildRig) change(org uuid.UUID, data string) {
	r.lock.Lock()
	r.data[org] = data
	r.lock.Unlock()
	r.hub.OrgChanged(org.String())
}

func (r *buildRig) Org(ctx context.Context, org uuid.UUID) (*gatewayv1.Snapshot, error) {
	r.lock.Lock()
	n, data := len(r.runs[org]), r.data[org]
	r.runs[org] = append(r.runs[org], buildRun{start: r.now()})
	r.atOnce[org]++
	r.most[org] = max(r.most[org], r.atOnce[org])
	p := r.plan(org, n)
	r.lock.Unlock()
	defer func() {
		r.lock.Lock()
		defer r.lock.Unlock()
		r.atOnce[org]--
		r.runs[org][n].end = r.now()
	}()
	if p.deaf {
		ctx = context.WithoutCancel(ctx)
	}
	var over <-chan time.Time
	if p.takes > 0 {
		over = time.After(p.takes)
	}
	select {
	case <-over:
		return &gatewayv1.Snapshot{CedarPolicies: data}, p.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *buildRig) Pool(_ context.Context, org *gatewayv1.Snapshot, _, _ uuid.UUID) (*gatewayv1.Snapshot, error) {
	return proto.CloneOf(org), nil
}

// built are the builds of org so far.
func (r *buildRig) built(org uuid.UUID) []buildRun {
	r.lock.Lock()
	defer r.lock.Unlock()
	return slices.Clone(r.runs[org])
}

// highest is the most builds of org that ran at once.
func (r *buildRig) highest(org uuid.UUID) int {
	r.lock.Lock()
	defer r.lock.Unlock()
	return r.most[org]
}

// wantStarts checks when the builds of org began.
func (r *buildRig) wantStarts(t *testing.T, org uuid.UUID, want ...time.Duration) {
	t.Helper()
	runs := r.built(org)
	got := make([]time.Duration, len(runs))
	for i, b := range runs {
		got[i] = b.start
	}
	if !slices.Equal(got, want) {
		t.Fatalf("builds began at %v, want %v", got, want)
	}
}

// wantSent checks the data that waits for the gateway of s; empty: nothing new.
func wantSent(t *testing.T, s *stream, want string) {
	t.Helper()
	snap, _ := s.take()
	if got := snap.GetCedarPolicies(); got != want || (snap == nil) != (want == "") {
		t.Fatalf("%q waits for the gateway, want %q", got, want)
	}
}
