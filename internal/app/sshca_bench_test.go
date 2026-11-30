package app

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/gateway/dbproxy/hotpath"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// connectOverhead times n connections running "exit 0" through the gateway
// on the ssh_ca resource ca and on the private_key resource key,
// interleaved, and returns what ssh_ca adds to the p99 (spec 13 §4.1
// "Подключение": a key pair, one SignTargetCert call and a signature).
func (s *stack) connectOverhead(t *testing.T, ca, key string, n int) time.Duration {
	t.Helper()
	timed := func(name string) time.Duration {
		start := time.Now()
		out, code := s.exec(t, s.gwSSH, "alice+"+name, "exit 0")
		require.Zero(t, code, out)
		return time.Since(start)
	}
	withCA, withKey := make([]time.Duration, n), make([]time.Duration, n)
	for i := range n {
		withCA[i], withKey[i] = timed(ca), timed(key)
	}
	t.Logf("p50 %v over %v, p99 %v over %v", hotpath.Pct(withCA, 50), hotpath.Pct(withKey, 50), hotpath.Pct(withCA, 99), hotpath.Pct(withKey, 99))
	return hotpath.Pct(withCA, 99) - hotpath.Pct(withKey, 99)
}

// keyResource creates the resource name on a target that accepts one
// private key, stored as its private_key credential, bound to alice.
func (s *stack) keyResource(t *testing.T, name string) {
	t.Helper()
	key, signer := pemKey(t)
	tg := sshtest.StartTarget(t, "", signer.PublicKey())
	host, port := hostPort(t, tg.Addr)
	id := s.createResource(t, s.gatewayID, name, "ssh", &sshv1.Config{Host: host, Port: port, Login: "root"}, "", true)
	_, err := s.api.res.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: id.String(), Kind: "private_key", Value: key}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, code := s.exec(t, s.gwSSH, "alice+"+name, "exit 0")
		return code == 0
	}, settle, 100*time.Millisecond)
}

// TestHotPathSSHCAConnectOverhead holds the 30 ms budget of what an ssh_ca
// resource adds to the p99 of a connection over a private_key one, best of
// 3; it runs only with HOT_BUDGET=1 and alone. The sshtest CA target
// accepts only certificates, so the private_key resource has its own
// in-process target of the same kind.
func TestHotPathSSHCAConnectOverhead(t *testing.T) {
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the hot-path budgets (make bench-hot)")
	}
	s := startStack(t)
	s.enrollHost(t, "ca", "")
	s.keyResource(t, "key")
	s.connectOverhead(t, "ca", "key", 20) // the signer caches and the pools
	hotpath.BestOf(t, func() (bool, string) {
		d := s.connectOverhead(t, "ca", "key", 200)
		return d <= 30*time.Millisecond, fmt.Sprintf("added p99 %v", d)
	})
}
