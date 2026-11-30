package identity

import (
	"os"
	"testing"
	"time"
)

// BenchmarkSignTargetCert is one connection's SignTargetCert with a warm
// signer cache: the session query and the signature.
func BenchmarkSignTargetCert(b *testing.B) {
	s := newTargetStand(b, `{"host": "10.0.0.1", "login": "alice"}`)
	pub := newHostKey(b)
	if _, err := s.sign("alice", pub); err != nil { // creates the CA, warms the cache
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := s.sign("alice", pub); err != nil {
			b.Fatal(err)
		}
	}
}

// TestHotPathSignTargetCert holds the 5 ms/op budget of
// BenchmarkSignTargetCert, best of 3; it runs only with HOT_BUDGET=1 and alone.
func TestHotPathSignTargetCert(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	const n = 300
	s := newTargetStand(t, `{"host": "10.0.0.1", "login": "alice"}`)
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
