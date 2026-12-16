package identity

import (
	"os"
	"testing"
	"time"
)

// keyStoreTargetStand is a target stand whose target CA lives in the
// in-memory key store, its signer cache warm.
func keyStoreTargetStand(tb testing.TB) targetStand {
	tb.Helper()
	s := newTargetStand(tb, `{"host": "10.0.0.1", "login": "alice"}`)
	rig := newStoreRig(tb)
	s.svc.cfg.KeyStores = rig.reg
	if _, err := s.sign("alice", newHostKey(tb)); err != nil { // creates the CA
		tb.Fatal(err)
	}
	ref, pub := rig.key(tb, s.f.OrgID)
	storeCurrent(tb, s.pool, s.f.OrgID, CAPurposeTarget, ref, pub)
	if _, err := s.sign("alice", newHostKey(tb)); err != nil { // warms the cache
		tb.Fatal(err)
	}
	return s
}

// BenchmarkSignTargetCertKeyStore is BenchmarkSignTargetCert with the target
// CA in a key store without latency: the session query, the grant check and
// one store signature.
func BenchmarkSignTargetCertKeyStore(b *testing.B) {
	s := keyStoreTargetStand(b)
	pub := newHostKey(b)
	for b.Loop() {
		if _, err := s.sign("alice", pub); err != nil {
			b.Fatal(err)
		}
	}
}

// TestHotPathSignTargetCertKeyStore holds the 5 ms/op budget of
// BenchmarkSignTargetCertKeyStore, best of 3; it runs only with HOT_BUDGET=1
// and alone.
func TestHotPathSignTargetCertKeyStore(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	const n = 300
	s := keyStoreTargetStand(t)
	pub := newHostKey(t)
	var results []time.Duration
	for range 3 {
		start := time.Now()
		for range n {
			if _, err := s.sign("alice", pub); err != nil {
				t.Fatal(err)
			}
		}
		perOp := time.Since(start) / n
		t.Logf("%v/op", perOp)
		if perOp <= 5*time.Millisecond {
			return
		}
		results = append(results, perOp)
	}
	t.Errorf("over the 5 ms/op budget in 3 attempts: %v", results)
}
