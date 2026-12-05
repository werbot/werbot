package werbottest

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"testing/fstest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// compat is the module of these tests: saml, one job kind and one table.
func init() {
	sdk.Register(sdk.Module{Name: "compat", Features: []sdk.Feature{sdk.FeatureSAML},
		Migrations: fstest.MapFS{"migrations/00001_init.sql": {Data: []byte(
			"-- +goose Up\nCREATE TABLE ee_compat (id int);\n-- +goose Down\nDROP TABLE ee_compat;\n")}},
		Init: func(_ context.Context, h sdk.Host) error {
			h.Jobs().AddWorker("compat.job", func(context.Context, json.RawMessage) error { return nil })
			return nil
		}})
}

func TestWerbottestStart(t *testing.T) {
	s := Start(t, Options{Features: []sdk.Feature{sdk.FeatureSAML}, ExpiresAt: time.Now().Add(30 * 24 * time.Hour)})
	f, err := s.features(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "enterprise", f.GetEdition())
	assert.Equal(t, "warning", f.GetStatus())
	assert.Equal(t, []string{"saml"}, f.GetFeatures())
	assert.NotEqual(t, uuid.Nil, s.OrgID)
	assert.NotEqual(t, uuid.Nil, s.OwnerID)
	assert.Empty(t, s.GatewaySSHAddr, "no gateway")
	assert.True(t, s.tableExists(t, "ee_compat"), "module migrations ran")

	s.DeleteLicense(t)
	f, err = s.features(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "none", f.GetStatus())
	assert.Empty(t, f.GetFeatures())
}

func TestWerbottestGateway(t *testing.T) {
	s := Start(t, Options{Gateway: true})
	require.NotEmpty(t, s.GatewaySSHAddr)
	res, err := werbotv1connect.NewGatewayServiceClient(s.Client, s.URL).ListGateways(context.Background(),
		connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetGateways(), 1)
	assert.Equal(t, "local", res.Msg.GetGateways()[0].GetName())

	var hostKey gossh.PublicKey
	_, _ = gossh.Dial("tcp", s.GatewaySSHAddr, &gossh.ClientConfig{User: "nobody", Timeout: 10 * time.Second,
		HostKeyCallback: func(_ string, _ net.Addr, k gossh.PublicKey) error { hostKey = k; return nil }})
	assert.NotNil(t, hostKey, "the SSH handshake completes")
}

func TestRunArgs(t *testing.T) {
	pool, url := dbtest.New(t)
	vars := serverEnv(t, url)
	getenv := func(k string) string { return vars[k] }
	issuer, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	require.NoError(t, Run(context.Background(), []string{"migrate"}, getenv, issuer))
	assert.True(t, (&Server{Pool: pool}).tableExists(t, "ee_compat"), "module migrations ran")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, nil, getenv, issuer) }()
	require.Eventually(t, func() bool {
		res, err := http.Get("http://" + vars["WERBOT_HTTP_ADDR"] + "/readyz")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, 30*time.Second, 50*time.Millisecond, "no args run the server")
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s")
	}
}

func TestWerbottestRunJob(t *testing.T) {
	s := Start(t, Options{})
	assert.Equal(t, "available", s.RunJob(t, "compat.job", nil, 2*time.Second), "no grant: the queue is not served")
	s.SetLicense(t, []sdk.Feature{sdk.FeatureSAML}, time.Now().AddDate(1, 0, 0))
	assert.Equal(t, "completed", s.RunJob(t, "compat.job", map[string]int{"n": 1}, 10*time.Second))
}

func TestDB(t *testing.T) {
	assert.True(t, (&Server{Pool: DB(t)}).tableExists(t, "ee_compat"), "module migrations ran")
}

// tableExists reports whether the table name exists in the server's database.
func (s *Server) tableExists(t *testing.T, name string) bool {
	t.Helper()
	var ok bool
	require.NoError(t, s.Pool.QueryRow(context.Background(), "SELECT to_regclass($1) IS NOT NULL", name).Scan(&ok))
	return ok
}
