package secrets

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/werbot/werbot/sdk/secrets"
)

// serviceAccountTokenPath is the projected Kubernetes service account token
// of the gateway's pod; tests point it elsewhere.
var serviceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token" //nolint:gosec // a file path, not a credential

// hostAuth is the secrets.Auth of this gateway: login material comes from the
// server (workload JWT, stored secret_id or token) or from the pod (service
// account token), and store addresses are dialled through the gateway's dialer.
// It keeps no material: every Login asks again. podToken allows the service
// account token: a gateway that denies local targets (the embedded one) never
// reads it, so the server's pod identity never goes to a store address.
type hostAuth struct {
	ctl      Control
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	podToken bool
}

// Login returns the material of store.AuthMethod. Every failure is
// secrets.ErrUnavailable and never carries the cause's text.
func (a *hostAuth) Login(ctx context.Context, store secrets.Store) (string, time.Duration, error) {
	switch store.AuthMethod {
	case "jwt":
		jwt, exp, err := a.ctl.IssueWorkloadJWT(ctx, store.ID)
		if err != nil {
			return "", 0, loginFailed("workload jwt")
		}
		return jwt, time.Until(exp), nil
	case "approle", "token":
		secret, err := a.ctl.GetSecretStoreAuth(ctx, store.ID)
		if err != nil {
			return "", 0, loginFailed("stored secret")
		}
		return secret, 0, nil
	case "kubernetes":
		if !a.podToken {
			return "", 0, loginFailed("service account token: local targets denied")
		}
		b, err := os.ReadFile(serviceAccountTokenPath)
		if err != nil {
			return "", 0, loginFailed("service account token")
		}
		return strings.TrimSpace(string(b)), 0, nil
	}
	return "", 0, loginFailed("auth method")
}

// DialContext is the optional dial hook providers use for store addresses (Ruling G2).
func (a *hostAuth) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return a.dial(ctx, network, addr)
}

func loginFailed(what string) error { return fmt.Errorf("%w: %s", secrets.ErrUnavailable, what) }
