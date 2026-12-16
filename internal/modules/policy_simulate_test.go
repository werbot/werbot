package modules

import (
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

var (
	allow    = sdk.Decision{Allow: true}
	deny     = sdk.Decision{}
	mfaDeny  = sdk.Decision{Obligations: []string{"mfa"}}
	baseTime = time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
)

func recordAt(i int) session.Recorded {
	return session.Recorded{EventID: uuid.NewString(), At: baseTime.Add(time.Duration(i) * time.Minute)}
}

// compare adds every record to a changes, as simulate does one by one.
func compare(recs []session.Recorded, before, after []sdk.Decision) sdk.Simulation {
	c := changes{Simulation: sdk.Simulation{Evaluated: len(recs)}}
	for i, r := range recs {
		c.add(r, before[i], after[i])
	}
	return c.Simulation
}

// TestSimulateRecordCap: simulate refuses more records than the history
// sources give (3 × SimulatePerSource) before it compiles anything.
func TestSimulateRecordCap(t *testing.T) {
	_, err := hostPolicy{}.simulate(t.Context(), uuid.New(), nil, make([]session.Recorded, simulateMaxRecords+1))
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	assert.Equal(t, 120_000, simulateMaxRecords)
}

// TestCompare: records come newest first, as DecisionHistory returns them.
func TestCompare(t *testing.T) {
	recs := []session.Recorded{recordAt(3), recordAt(2), recordAt(1), recordAt(0)}
	sim := compare(recs, []sdk.Decision{allow, deny, allow, deny}, []sdk.Decision{allow, mfaDeny, deny, allow})
	assert.Equal(t, 4, sim.Evaluated)
	assert.Equal(t, []int{1, 1, 1}, []int{sim.BecameAllowed, sim.BecameDenied, sim.ObligationsChanged})
	assert.Equal(t, []sdk.SimulationChange{
		{Direction: sdk.ObligationsChanged, Record: recordedDecision(recs[1]), Before: deny, After: mfaDeny},
		{Direction: sdk.BecameDenied, Record: recordedDecision(recs[2]), Before: allow, After: deny},
		{Direction: sdk.BecameAllowed, Record: recordedDecision(recs[3]), Before: deny, After: allow},
	}, sim.Examples, "newest first")

	// 25 changes of one direction: the 20 newest are examples.
	recs, before, after := nil, []sdk.Decision(nil), []sdk.Decision(nil)
	for n := range 25 {
		recs = append(recs, recordAt(24-n))
		before, after = append(before, allow), append(after, deny)
	}
	sim = compare(recs, before, after)
	assert.Equal(t, 25, sim.BecameDenied)
	require.Len(t, sim.Examples, SimulateExamples)
	for i, c := range sim.Examples {
		assert.Equal(t, baseTime.Add(time.Duration(24-i)*time.Minute), c.Record.At)
	}

	// 25 changes of each of two directions, interleaved: 20 newest of each.
	recs, before, after = nil, nil, nil
	for n := range 50 {
		recs = append(recs, recordAt(49-n))
		if n%2 == 0 {
			before, after = append(before, allow), append(after, deny)
		} else {
			before, after = append(before, deny), append(after, allow)
		}
	}
	sim = compare(recs, before, after)
	assert.Equal(t, []int{25, 25}, []int{sim.BecameDenied, sim.BecameAllowed})
	require.Len(t, sim.Examples, 2*SimulateExamples)
	for i, c := range sim.Examples {
		assert.Equal(t, baseTime.Add(time.Duration(49-i)*time.Minute), c.Record.At, "the 40 newest: 20 of each direction")
	}
}

// BenchmarkSimulate decides 120 000 synthetic records from 2 000 addresses
// twice against a blocklist of 50 000 networks and reports the peak heap.
func BenchmarkSimulate(b *testing.B) {
	w := newPolicyWorld(b)
	_, err := w.pool.Exec(b.Context(), `INSERT INTO ip_blocklist (cidr, source)
		SELECT format('11.%s.%s.0/24', i / 256, i % 256)::cidr, 'bench' FROM generate_series(0, 49999) i`)
	require.NoError(b, err)
	h := hostPolicy{policy: w.cfg.Policy, history: w.cfg.History}
	users := []uuid.UUID{w.f.MemberID, w.f.OtherMemberID, w.f.AdminID}
	recs := make([]session.Recorded, 120_000)
	for i := range recs {
		ip := netip.AddrFrom4([4]byte{10, 1, byte(i % 2000 / 256), byte(i % 2000 % 256)})
		recs[i] = session.Recorded{Source: "session.start", EventID: uuid.NewString(), At: baseTime.Add(-time.Duration(i) * time.Second),
			Allowed: true, UserID: users[i%3], ResourceID: w.f.ResourceID, Op: sdk.OpConnect, Kind: "terminal", IP: ip}
	}
	drafts := []sdk.PolicyDraft{forbid(b, w.f.MemberID)}
	var peak atomic.Uint64
	done := make(chan struct{})
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peak.Load() {
					peak.Store(ms.HeapAlloc)
				}
			}
		}
	}()
	for b.Loop() {
		sim, err := h.simulate(b.Context(), w.f.OrgID, drafts, recs)
		require.NoError(b, err)
		require.Equal(b, 40_000, sim.BecameDenied)
	}
	close(done)
	b.ReportMetric(float64(peak.Load())/(1<<20), "peak-heap-MiB")
}
