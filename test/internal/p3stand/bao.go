package p3stand

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// The OpenBao of the stand (test/targets/phase3.yaml): dev mode, root token
// root, KV v2 at secret/. The server's JWKS and issuer are on the stand's
// WERBOT_PUBLIC_URL.
const (
	baoRootToken = "root" // dev-mode token of the test stand
	baoAudience  = "werbot-p3stand-bao"
	standIssuer  = "http://nginx"
	baoPolicy    = `path "secret/data/werbot/*" { capabilities = ["read"] }
path "sys/internal/ui/mounts/secret" { capabilities = ["read"] }`
)

type obj = map[string]any

// setupBao configures OpenBao at addr for the gateways of pool: the jwt
// login of docs/vault.md (role werbot, bound to the pool and baoAudience),
// the read policy and the two secrets the vault-* resources reference.
func setupBao(ctx context.Context, addr string, pool uuid.UUID, dbSecret, sshSecret string) error {
	for _, c := range []struct {
		path string
		body obj
	}{
		{"sys/auth/jwt", obj{"type": "jwt"}},
		{"auth/jwt/config", obj{"jwks_url": standIssuer + "/oauth/keys", "bound_issuer": standIssuer}},
		{"sys/policies/acl/werbot-read", obj{"policy": baoPolicy}},
		{"auth/jwt/role/werbot", obj{"role_type": "jwt", "bound_audiences": []string{baoAudience}, "user_claim": "sub",
			"bound_claims": obj{"werbot_pool": pool.String()}, "token_policies": []string{"werbot-read"}, "token_ttl": "1h"}},
		{"secret/data/werbot/db", obj{"data": obj{"password": dbSecret}}},
		{"secret/data/werbot/ssh", obj{"data": obj{"password": sshSecret}}},
	} {
		if err := baoPost(ctx, addr, c.path, c.body); err != nil {
			return err
		}
	}
	return nil
}

// baoPost POSTs body to /v1/path as root; the error never carries the body.
func baoPost(ctx context.Context, addr, path string, body obj) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr+"/v1/"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", baoRootToken)
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("openbao %s: %w", path, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("openbao %s: status %d: %s", path, res.StatusCode, msg)
	}
	return nil
}
