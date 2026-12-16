package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/keystore/keystoretest"
	"github.com/werbot/werbot/sdk"
)

// kmsStore is a keystoretest store of feature kms.
type kmsStore struct{ *keystoretest.Store }

func (kmsStore) Feature() sdk.Feature { return sdk.FeatureKMS }

// TestServeModuleKeyStore: a module's key store joins the server's registry,
// whose signers report to /metrics; KeyStoreInUse answers from the CA keys
// of the organization.
func TestServeModuleKeyStore(t *testing.T) {
	pool, _ := dbtest.New(t)
	var (
		inUse    bool
		inUseErr error
	)
	modules := []sdk.Module{{Name: "kms", Features: []sdk.Feature{sdk.FeatureKMS}, Init: func(ctx context.Context, h sdk.Host) error {
		h.AddKeyStore(kmsStore{keystoretest.New("test_kms")})
		inUse, inUseErr = h.KeyStoreInUse(ctx, uuid.New(), "test_kms")
		return nil
	}}}
	cfg := config.Config{HTTPAddr: freeAddr(t), MetricsAddr: freeAddr(t)}
	startServe(t, cfg, pool, modules, fstest.MapFS{}, slog.New(slog.DiscardHandler))

	require.Eventually(t, func() bool {
		res, err := http.Get("http://" + cfg.MetricsAddr + "/metrics")
		if err != nil {
			return false
		}
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		return err == nil && strings.Contains(string(b), `werbot_key_store_sign_errors_total{kind="test_kms"} 0`)
	}, 5*time.Second, 20*time.Millisecond, "the module's store reports to the server's metrics")
	require.NoError(t, inUseErr, "the core check is served")
	assert.False(t, inUse, "no key of the organization is in the store")
}
