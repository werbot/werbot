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

// p3Material is the material of the vault login methods: the methods of a
// provider without Describer (P3 providers log in like vault).
var p3Material = map[string]secrets.Material{
	"jwt": secrets.MaterialJWT, "approle": secrets.MaterialSecret, "token": secrets.MaterialSecret,
	"kubernetes": secrets.MaterialSAToken,
}

// hostAuth is the secrets.Auth of this gateway: login material comes from the
// server (workload JWT, stored secret, workload certificate) or from the pod
// (service account token), and store addresses are dialled through the
// gateway's dialer. It keeps no material but the workload certificates
// (certs): every Login asks again. podToken allows the service account
// token: a gateway that denies local targets (the embedded one) never reads
// it, so the server's pod identity never goes to a store address.
type hostAuth struct {
	secrets.Implemented
	ctl      Control
	dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	podToken bool
	certs    certCache
}

// material is the material store.AuthMethod needs: from the Describer of
// the store's kind, else as a vault method.
func material(store secrets.Store) secrets.Material {
	methods := p3Material
	if p, ok := secrets.Lookup(store.Kind); ok {
		if d, ok := p.(secrets.Describer); ok {
			methods = d.AuthMethods()
		}
	}
	return methods[store.AuthMethod]
}

// Login returns the material of store.AuthMethod; a certificate method
// needs none here (the provider asks Certificate). Every failure is
// secrets.ErrUnavailable and never carries the cause's text.
func (a *hostAuth) Login(ctx context.Context, store secrets.Store) (string, time.Duration, error) {
	switch material(store) {
	case secrets.MaterialJWT:
		jwt, exp, err := a.JWT(ctx, store)
		if err != nil {
			return "", 0, err
		}
		return jwt, time.Until(exp), nil
	case secrets.MaterialSecret:
		secret, err := a.ctl.GetSecretStoreAuth(ctx, store.ID)
		if err != nil {
			return "", 0, loginFailed("stored secret")
		}
		return secret, 0, nil
	case secrets.MaterialSAToken:
		return a.podServiceToken()
	case secrets.MaterialCert:
		return "", 0, nil
	}
	return "", 0, loginFailed("auth method")
}

// podServiceToken reads the pod's projected service account token.
func (a *hostAuth) podServiceToken() (string, time.Duration, error) {
	if !a.podToken {
		return "", 0, loginFailed("service account token: local targets denied")
	}
	b, err := os.ReadFile(serviceAccountTokenPath)
	if err != nil {
		return "", 0, loginFailed("service account token")
	}
	return strings.TrimSpace(string(b)), 0, nil
}

// JWT asks the server for a workload JWT of this gateway for store.
func (a *hostAuth) JWT(ctx context.Context, store secrets.Store) (string, time.Time, error) {
	jwt, exp, err := a.ctl.IssueWorkloadJWT(ctx, store.ID)
	if err != nil {
		return "", time.Time{}, loginFailed("workload jwt")
	}
	return jwt, exp, nil
}

// DialContext is the optional dial hook providers use for store addresses (Ruling G2).
func (a *hostAuth) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return a.dial(ctx, network, addr)
}

func loginFailed(what string) error { return fmt.Errorf("%w: %s", secrets.ErrUnavailable, what) }
