package tunnel

import (
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
)

const ms = time.Millisecond

// However many changes come, an organization has one build at a time, "*" included, and
// the changes of one build nothing for another.
func TestOneBuildPerOrganization(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{takes: 2 * time.Second} }
		sa, sb := r.stream(t, r.a), r.stream(t, r.b)
		for i := range 100 {
			r.change(r.a, strconv.Itoa(i))
			time.Sleep(100 * ms)
		}
		if n := len(r.built(r.b)); n != 0 {
			t.Fatalf("%d builds of an organization without a change", n)
		}
		for i := range 100 {
			r.change(r.a, strconv.Itoa(100+i))
			if i%7 == 0 {
				r.hub.OrgChanged("*")
			}
			time.Sleep(100 * ms)
		}
		r.until(40 * time.Second)
		for _, org := range []uuid.UUID{r.a, r.b} {
			if n := r.highest(org); n != 1 {
				t.Errorf("%d builds at once, want 1", n)
			}
		}
		if n := len(r.built(r.a)); n < 9 || n > 12 {
			t.Errorf("%d builds of 2 s in 20 s of changes, want them one after the other", n)
		}
		wantSent(t, sa, "199")
		if snap, _ := sb.take(); snap == nil {
			t.Error(`"*" reached no gateway of the second organization`)
		}
	})
}

// All changes during a build ask for one more build.
func TestChangesDuringBuildAskForOneNext(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{takes: 3 * time.Second} }
		s := r.stream(t, r.a)
		r.change(r.a, "first") // built from 0.5 to 3.5
		r.until(600 * ms)
		for i := range 50 {
			r.change(r.a, strconv.Itoa(i))
			time.Sleep(50 * ms)
		}
		r.until(20 * time.Second)
		r.wantStarts(t, r.a, 500*ms, 3500*ms)
		wantSent(t, s, "49")
	})
}

// A build that has begun does not answer for a change after its start: the next one does,
// also for what is changed while that one waits.
func TestChangeWaitsForLaterBuild(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{takes: 3 * time.Second} }
		s := r.stream(t, r.a)
		r.change(r.a, "bound")
		r.until(600 * ms)
		r.change(r.a, "revoked")
		r.until(2 * time.Second) // the next build waits
		r.change(r.a, "revoked twice")
		r.until(3600 * ms)
		wantSent(t, s, "bound")
		r.until(7 * time.Second)
		wantSent(t, s, "revoked twice")
	})
}

// "*" and a change share the build that is asked and has not begun, whichever came first.
func TestStarJoinsAskedBuild(t *testing.T) {
	for name, order := range map[string][2]string{"change first": {"a", "*"}, "star first": {"*", "a"}} {
		t.Run(name, func(t *testing.T) {
			onBuildRig(t, func(t *testing.T, r *buildRig) {
				r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{takes: 4 * time.Second} }
				r.stream(t, r.a)
				r.change(r.a, "first") // built from 0.5 to 4.5
				for i, what := range order {
					r.until(time.Duration(i+1) * time.Second)
					if what == "a" {
						what = r.a.String()
					}
					r.hub.OrgChanged(what)
				}
				r.until(20 * time.Second)
				r.wantStarts(t, r.a, 500*ms, 4500*ms)
			})
		})
	}
}

// A build that fails lets the asked one begin at once, without the pause of a retry.
func TestFailedBuildLetsWaitingOneStart(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = func(_ uuid.UUID, n int) buildPlan {
			if n < 3 {
				return buildPlan{takes: 2 * time.Second, err: apperr.ErrUnavailable}
			}
			return buildPlan{takes: time.Second}
		}
		s := r.stream(t, r.a)
		for i := range 4 {
			r.until(time.Duration(i) * 2 * time.Second)
			r.change(r.a, strconv.Itoa(i))
		}
		r.until(20 * time.Second)
		r.wantStarts(t, r.a, 500*ms, 2500*ms, 4500*ms, 6500*ms)
		wantSent(t, s, "3")
	})
}

// No organization waits for another: neither for one whose build hangs, nor for "*".
func TestOrganizationsDoNotWait(t *testing.T) {
	onBuildRig(t, func(t *testing.T, r *buildRig) {
		r.plan = func(org uuid.UUID, _ int) buildPlan {
			if org == r.b {
				return buildPlan{takes: 100 * ms}
			}
			return buildPlan{}
		}
		s := r.stream(t, r.b)
		for range 2 * refreshParallel {
			r.stream(t, uuid.New())
		}
		r.hub.OrgChanged("*")
		r.until(time.Second) // "*" waits for refreshParallel builds that hang
		r.change(r.b, "changed")
		r.until(1700 * ms)
		wantSent(t, s, "changed")
	})
}

// Shutdown waits neither for the builds nor for what waits behind them, and all of them end.
func TestShutdownDuringBuild(t *testing.T) {
	for name, at := range map[string]time.Duration{"one build": 2 * time.Second, "two builds": 7 * time.Second} {
		t.Run(name, func(t *testing.T) {
			onBuildRig(t, func(t *testing.T, r *buildRig) {
				r.plan = func(uuid.UUID, int) buildPlan { return buildPlan{} }
				r.stream(t, r.a)
				for r.now() < at {
					r.change(r.a, "x")
					time.Sleep(100 * ms)
				}
				synctest.Wait()
				before, builds := r.now(), len(r.built(r.a))
				r.hub.Shutdown()
				synctest.Wait()
				r.lock.Lock()
				defer r.lock.Unlock()
				if r.now() != before || r.atOnce[r.a] != 0 || len(r.runs[r.a]) > builds+1 {
					t.Fatalf("%v later %d builds run, %d of %d were begun after it", r.now()-before, r.atOnce[r.a], len(r.runs[r.a])-builds, len(r.runs[r.a]))
				}
			})
		})
	}
}
