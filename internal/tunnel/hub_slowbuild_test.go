package tunnel

import (
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
)

// steps gives the n-th build the n-th plan, and one of a second after the last.
func steps(plans ...buildPlan) func(uuid.UUID, int) buildPlan {
	return func(_ uuid.UUID, n int) buildPlan {
		if n < len(plans) {
			return plans[n]
		}
		return buildPlan{takes: time.Second}
	}
}

// A build that hangs holds the next one for 5 s. Its context ends it after 10 s.
func TestHungBuildHoldsNextForFiveSeconds(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = steps(buildPlan{})
		s := r.stream(t, r.a)
		r.change(r.a, "first")
		r.until(time.Second)
		r.change(r.a, "second")
		r.until(6600 * ms)
		wantSent(t, s, "second")
		r.until(10600 * ms)
		wantSent(t, s, "")
		runs := r.built(r.a)
		if len(runs) != 2 || runs[1].start != 5500*ms || runs[0].end != 10500*ms {
			t.Fatalf("builds %v, want the second from 5.5 s and the end of the first at 10.5 s", runs)
		}
	})
}

// When two builds hang, the first one ends after its 10 s, and the next begins then: 5 s
// after the change that asked for it. Without such a change it is the retry of the first.
func TestBothBuildsHang(t *testing.T) {
	for name, c := range map[string]struct {
		change time.Duration // a third change, during the second build
		start  time.Duration // of the third build
	}{
		"a change waits":  {5600 * ms, 10500 * ms},
		"no change waits": {0, 11 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			onBuildRig(t, func(t *testing.T, r *buildRig) {
				r.plan = steps(buildPlan{}, buildPlan{})
				s := r.stream(t, r.a)
				r.change(r.a, "first")
				r.until(600 * ms)
				r.change(r.a, "last")
				if c.change > 0 {
					r.until(c.change)
					r.change(r.a, "last")
				}
				r.until(c.start + time.Second)
				wantSent(t, s, "last")
				r.wantStarts(t, r.a, 500*ms, 5500*ms, c.start)
				if n := r.highest(r.a); n != 2 {
					t.Fatalf("%d builds at once, want 2", n)
				}
			})
		})
	}
}

// A third build waits for the real end of one of the two, also when that comes later than
// the 10 s of its context.
func TestNeverThreeBuilds(t *testing.T) {
	deaf := func(takes time.Duration) buildPlan { return buildPlan{takes: takes, deaf: true} }
	for name, c := range map[string]struct {
		plans       []buildPlan
		pause, goOn time.Duration // no changes in between
		starts      []time.Duration
	}{
		"the first one ends": {
			plans:  []buildPlan{deaf(14 * time.Second), deaf(50 * time.Second)},
			starts: []time.Duration{500 * ms, 5500 * ms, 14500 * ms, 15500 * ms},
		},
		"the first one goes on": {
			plans:  []buildPlan{deaf(50 * time.Second), {takes: time.Second}, deaf(12 * time.Second)},
			starts: []time.Duration{500 * ms, 5500 * ms, 6500 * ms, 18500 * ms},
		},
		"the first one goes on alone for a while": {
			plans: []buildPlan{deaf(50 * time.Second), {takes: time.Second}, deaf(12 * time.Second)},
			pause: 5400 * ms, goOn: 8 * time.Second,
			starts: []time.Duration{500 * ms, 5500 * ms, 8500 * ms, 20500 * ms},
		},
		"both end at the same time": {
			plans:  []buildPlan{deaf(17 * time.Second), deaf(12 * time.Second)},
			starts: []time.Duration{500 * ms, 5500 * ms, 17500 * ms, 18500 * ms},
		},
	} {
		t.Run(name, func(t *testing.T) {
			onBuildRig(t, func(t *testing.T, r *buildRig) {
				defer time.Sleep(time.Minute) // the deaf builds end
				r.plan = steps(c.plans...)
				s := r.stream(t, r.a)
				for i := range 200 {
					if r.now() < c.pause || r.now() >= c.goOn {
						r.change(r.a, strconv.Itoa(i))
					}
					time.Sleep(100 * ms)
				}
				r.until(30 * time.Second)
				if n := r.highest(r.a); n != 2 {
					t.Errorf("%d builds at once, want 2", n)
				}
				for i, b := range r.built(r.a) {
					if i < len(c.starts) && b.start != c.starts[i] {
						t.Errorf("build %d began at %v, want %v", i, b.start, c.starts[i])
					}
				}
				wantSent(t, s, "199")
			})
		})
	}
}

// The older of two builds ends last: its snapshot is dropped.
func TestOldBuildDoesNotReplaceNewer(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = steps(buildPlan{takes: 8 * time.Second})
		s := r.stream(t, r.a)
		r.change(r.a, "bound")
		r.until(time.Second)
		r.change(r.a, "revoked")
		r.until(7 * time.Second)
		wantSent(t, s, "revoked")
		r.until(30 * time.Second)
		if runs := r.built(r.a); len(runs) != 2 || runs[0].end != 8500*ms {
			t.Fatalf("builds %v, want two and the end of the first at 8.5 s", runs)
		}
		wantSent(t, s, "")
	})
}

// The same through a real stream: the gateway gets nothing after the newer snapshot.
func TestOldBuildDoesNotReachGateway(t *testing.T) {
	b := newBench(t, func(h *Hub) { h.debounce = 20 * ms })
	tag := "bound"
	pools, conns := refreshCase(t, b, 1, &tag)
	release := holdBuilds(t, b.f)
	b.hub.OrgChanged(b.org.String())
	eventually(t, func() bool { return b.f.buildCount(b.org, pools[0]) == 2 }, "the older build")
	b.f.hold.Store(nil) // for the newer build
	b.f.with(func(*fake) { tag = "revoked" })
	b.hub.OrgChanged(b.org.String())
	if got := conns[0].next(t, 8*time.Second).GetCedarPolicies(); got != "revoked" {
		t.Fatalf("the gateway got %q", got)
	}
	release()
	conns[0].quiet(t, 500*ms)
}

// Slow builds that work are delivered, however many changes come: at most two at once.
func TestSlowBuildsAreDelivered(t *testing.T) {
	for _, takes := range []time.Duration{5800 * ms, 9 * time.Second} {
		t.Run(takes.String(), func(t *testing.T) {
			onBuildRig(t, func(t *testing.T, r *buildRig) {
				r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{takes: takes} }
				s := r.stream(t, r.a)
				last := 0
				for i := 1; i <= 600; i++ { // for a minute; the data is its time in 0.1 s
					r.change(r.a, strconv.Itoa(i))
					r.until(time.Duration(i) * 100 * ms)
					if snap, _ := s.take(); snap != nil {
						last, _ = strconv.Atoi(snap.GetCedarPolicies())
					}
					// 5 s until the next build begins, its time, and the debounce of the first
					if old := time.Duration(i-last) * 100 * ms; old > 5500*ms+takes {
						t.Fatalf("the gateway has the data of %v ago", old)
					}
				}
				if n := r.highest(r.a); n != 2 {
					t.Fatalf("%d builds at once, want 2", n)
				}
			})
		})
	}
}
