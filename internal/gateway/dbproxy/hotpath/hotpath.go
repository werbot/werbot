// Package hotpath holds the helpers of the hot-path budget tests
// (TestHotPath*, make bench-hot) of the database connectors. Only tests
// import it.
package hotpath

import (
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"
)

// Attempts is how many attempts a budget gets; one must pass.
// ponytail: noise of shared CI runners. Tighten to one when a dedicated
// runner measures the budgets.
const Attempts = 3

// BestOf runs attempt up to Attempts times and stops at the first that
// meets its budget; it fails the test with the result of every attempt.
func BestOf(t testing.TB, attempt func() (ok bool, result string)) {
	t.Helper()
	var results []string
	for i := range Attempts {
		ok, result := attempt()
		t.Logf("attempt %d: %s", i+1, result)
		if ok {
			return
		}
		results = append(results, result)
	}
	t.Errorf("over budget in %d attempts: %v", Attempts, results)
}

// Pct is the q-th percentile of ds (0 ≤ q < 100); ds is not changed.
func Pct(ds []time.Duration, q int) time.Duration {
	s := slices.Clone(ds)
	slices.Sort(s)
	return s[(len(s)*q)/100]
}

// Stand is the address of the stand's database that env names (make
// e2e-databases); without it the test skips. A stream budget runs against
// the real database: a fake serving at memory speed would test the fake.
func Stand(t testing.TB, env string) string {
	t.Helper()
	addr := os.Getenv(env)
	if addr == "" {
		t.Skip("the stream budget runs against the stand database: " + env + " is not set (make e2e-databases)")
	}
	return addr
}

// Relay listens on loopback and relays each connection to addr: the
// reference of a stream budget (owner decision O7). It is a plain relay that
// shares no gateway code: one io.Copy per direction with the default
// buffer, both ends wrapped so that no ReaderFrom, WriterTo or splice takes
// over (Ruling CB1). The listener closes with the test.
func Relay(t testing.TB, addr string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go relay(c, addr)
		}
	}()
	return ln.Addr().String()
}

// relay relays c to addr until either side ends.
func relay(c net.Conn, addr string) {
	defer func() { _ = c.Close() }()
	u, err := net.Dial("tcp", addr)
	if err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(struct{ io.Writer }{u}, struct{ io.Reader }{c})
		_ = u.Close() // ends the reply side
	}()
	_, _ = io.Copy(struct{ io.Writer }{c}, struct{ io.Reader }{u})
}

// Stream is one attempt of a stream budget: it runs direct (to the
// database), ref (through Relay) and gw (through the gateway), each
// reading n bytes, once to warm up and then samples times interleaved. It
// passes when the gateway's median throughput is at least budget × the
// reference's: the gateway is held to what a minimal relay in the same run
// achieves, not to the direct path, which a relay hop never matches when
// the host's CPU is the bound. The gateway runs in the test's process: a
// collection before each read keeps one read's garbage out of the next
// one's time.
func Stream(t testing.TB, n, samples int, budget float64, direct, ref, gw func() error) (bool, string) {
	t.Helper()
	ops := [3]func() error{direct, ref, gw}
	var ds [3][]time.Duration
	for i := range samples + 1 {
		for k, op := range ops {
			runtime.GC()
			t0 := time.Now()
			if err := op(); err != nil {
				t.Fatalf("stream operation failed: %v", err)
			}
			if i > 0 { // the first is the warm-up
				ds[k] = append(ds[k], time.Since(t0))
			}
		}
	}
	var mbs [3]float64
	for k := range ds {
		mbs[k] = float64(n) / 1e6 / Pct(ds[k], 50).Seconds()
	}
	ratio := mbs[2] / mbs[1]
	return ratio >= budget, fmt.Sprintf("ratio %.3f of the reference (budget %.2f; direct %.0f MB/s, reference %.0f MB/s, gateway %.0f MB/s)",
		ratio, budget, mbs[0], mbs[1], mbs[2])
}
