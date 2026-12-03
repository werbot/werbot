package sshconnector

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
)

// sshCAAuth is the ssh_ca part of one connection: the session key pair, the
// certificate (signed in process) and the certificate signer.
func sshCAAuth(t testing.TB) func() {
	st := newCAStand(t)
	cfg := &sshv1.Config{Login: "alice", HostCertRequired: true}
	s := st.session(t, st.tg.Addr, cfg)
	s.SignCert = func(_ context.Context, login string, pub []byte) ([]byte, error) { return st.sign(login, pub) } // no call log
	return func() {
		if _, err := clientConfig(t.Context(), s, cfg, time.Second); err != nil {
			t.Fatal(err)
		}
	}
}

// BenchmarkSSHCAAuth is sshCAAuth per op.
func BenchmarkSSHCAAuth(b *testing.B) {
	auth := sshCAAuth(b)
	for b.Loop() {
		auth()
	}
}

// TestHotPathSSHCAAuth holds the 200 µs/op budget of BenchmarkSSHCAAuth,
// best of hotpath.Attempts; it runs only with HOT_BUDGET=1 and alone.
func TestHotPathSSHCAAuth(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	const n = 1000
	auth := sshCAAuth(t)
	hotpath.BestOf(t, func() (bool, string) {
		start := time.Now()
		for range n {
			auth()
		}
		perOp := time.Since(start) / n
		return perOp <= 200*time.Microsecond, fmt.Sprintf("%v/op", perOp)
	})
}
