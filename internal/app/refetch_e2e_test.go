package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// rotKind is the core kind "rot" of the rotation tests: Fetch answers
// rotOld, Refetch rotNew; it counts the Refetch calls.
type rotKind struct{}

var rotState struct {
	sync.Mutex
	old, fresh string
	refetches  int
}

func init() { secrets.Register(rotKind{}) }

func (rotKind) Kind() string         { return "rot" }
func (rotKind) Scheme() string       { return "rot" }
func (rotKind) Feature() sdk.Feature { return "" }

func (rotKind) AuthMethods() map[string]secrets.Material {
	return map[string]secrets.Material{"cert": secrets.MaterialCert}
}

func (rotKind) ValidateStore(s secrets.Store) (secrets.Store, error) { return s, nil }
func (rotKind) ValidateRef(secrets.Store, secrets.Ref) error         { return nil }

func (rotKind) Fetch(context.Context, secrets.Store, secrets.Ref, secrets.Auth) ([]byte, error) {
	rotState.Lock()
	defer rotState.Unlock()
	return []byte(rotState.old), nil
}

func (rotKind) Refetch(context.Context, secrets.Store, secrets.Ref, secrets.Auth, secrets.RetryHint) ([]byte, error) {
	rotState.Lock()
	defer rotState.Unlock()
	rotState.refetches++
	return []byte(rotState.fresh), nil
}

// rotate makes the store answer old, then fresh on a refetch.
func rotate(old, fresh string) {
	rotState.Lock()
	defer rotState.Unlock()
	rotState.old, rotState.fresh, rotState.refetches = old, fresh, 0
}

func refetchCalls() int {
	rotState.Lock()
	defer rotState.Unlock()
	return rotState.refetches
}

// loginProxy forwards connections to to and counts those that send data:
// SSH logins, not the bare TCP connects of the health probe.
func loginProxy(t *testing.T, to string) (string, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var logins atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go relayCounted(c, to, &logins)
		}
	}()
	return ln.Addr().String(), &logins
}

func relayCounted(c net.Conn, to string, logins *atomic.Int64) {
	defer c.Close()
	first := make([]byte, 1)
	if _, err := io.ReadFull(c, first); err != nil {
		return
	}
	logins.Add(1)
	up, err := net.Dial("tcp", to)
	if err != nil {
		return
	}
	defer up.Close()
	go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
	if _, err := up.Write(first); err == nil {
		_, _ = io.Copy(up, c)
	}
}

// rotStack is the e2e stack with the rot store "main" and the ssh resource
// srv, whose password is rot://main/app, at a target accepting targetPass
// behind a login-counting proxy.
func rotStack(t *testing.T, targetPass string) (*stack, uuid.UUID, *atomic.Int64) {
	t.Helper()
	s, hc := startStackEnv(t, nil)
	_, err := werbotv1connect.NewSecretStoreServiceClient(hc, s.url).CreateSecretStore(context.Background(), connect.NewRequest(
		&werbotv1.CreateSecretStoreRequest{Kind: "rot", Name: "main", Address: "https://rot.example.test", AuthMethod: "cert",
			PoolIds: []string{s.gatewayID.String()}}))
	require.NoError(t, err)
	tg := sshtest.StartTarget(t, targetPass, nil)
	addr, logins := loginProxy(t, tg.Addr)
	host, port := hostPort(t, addr)
	id := s.createResource(t, s.gatewayID, "srv", "ssh", &sshv1.Config{Host: host, Port: port, Login: "root"}, "", true)
	_, err = s.api.res.SetCredential(context.Background(), connect.NewRequest(&werbotv1.SetCredentialRequest{
		ResourceId: id.String(), Kind: "password", Ref: "rot://main/app"}))
	require.NoError(t, err)
	s.resourceReady(t, "srv")
	return s, id, logins
}

// fetchData is the data of every secret.fetch of session sid, waiting up to
// 20s for want of them.
func fetchData(t *testing.T, s *stack, sid string, want int) []map[string]any {
	t.Helper()
	var out []map[string]any
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		rows, err := s.pool.Query(context.Background(), `SELECT data FROM audit_event WHERE action = 'secret.fetch'
			AND data->>'session_id' = $1 ORDER BY (data->>'refetch') NULLS FIRST`, sid)
		require.NoError(c, err)
		defer rows.Close()
		out = nil
		for rows.Next() {
			var raw []byte
			require.NoError(c, rows.Scan(&raw))
			var d map[string]any
			require.NoError(c, json.Unmarshal(raw, &d))
			out = append(out, d)
		}
		assert.Len(c, out, want)
	}, 20*time.Second, 100*time.Millisecond)
	return out
}

// A target that refuses the stored value gets one more login with the
// value read again; both reads are audited, the second as a refetch.
func TestE2ERotationRetrySSH(t *testing.T) {
	rotate("old-e2e-pass", "new-e2e-pass")
	s, res, logins := rotStack(t, "new-e2e-pass")
	out, code := s.exec(t, s.gwSSH, "alice+srv", "echo ok")
	require.Equal(t, 0, code, out)
	assert.Equal(t, "ok\n", out)
	assert.EqualValues(t, 2, logins.Load())
	assert.Equal(t, 1, refetchCalls())

	fetches := fetchData(t, s, endedSession(t, s, res).String(), 2)
	assert.NotContains(t, fetches[0], "refetch")
	assert.Equal(t, true, fetches[1]["refetch"])
	assert.Equal(t, "app", fetches[1]["path"])
}

// A refetch that returns the refused value gets no second login: the
// session ends with an error after one attempt.
func TestE2ERotationSameValueNoSecondLogin(t *testing.T) {
	rotate("old-e2e-pass", "old-e2e-pass")
	s, res, logins := rotStack(t, "new-e2e-pass")
	out, code := s.exec(t, s.gwSSH, "alice+srv", "echo ok")
	assert.NotEqual(t, 0, code)
	assert.Contains(t, out, "Connection to srv failed")
	assert.EqualValues(t, 1, logins.Load())
	assert.Equal(t, 1, refetchCalls())

	var reason string
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT end_reason FROM session WHERE id = $1", endedSession(t, s, res)).Scan(&reason))
	assert.Equal(t, "error", reason)
}
