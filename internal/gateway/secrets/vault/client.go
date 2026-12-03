package vault

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/openbao/openbao/api/v2"

	"github.com/werbot/werbot/sdk/secrets"
)

// maxAnswer caps a Vault answer body; a larger one is ErrNotFound, like a
// value over the value cap (Ruling T6-b).
const maxAnswer = 1 << 20

// errForbidden marks a 403 on a read: the token may be revoked, so Fetch
// logs in once more before it reports ErrNotFound.
var errForbidden = errors.New("status 403")

// dialer is the optional dial hook of an secrets.Auth: the gateway hands its
// guarded dialer through it, so the store address follows the same rules
// as resource targets (Ruling G2).
type dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// newClient builds a client that reads no environment, follows no redirect,
// uses no proxy and trusts only ca_pem (or the system roots) at TLS 1.2+
// (Ruling G1). rt replaces the transport in tests.
func newClient(store secrets.Store, auth secrets.Auth, rt http.RoundTripper) (*api.Client, error) {
	if !secrets.ValidAddress(store.Address) || !secrets.ValidNamespace(store.Namespace) {
		return nil, fmt.Errorf("%w: vault store config", secrets.ErrUnavailable)
	}
	if rt == nil {
		t, err := transport(store.CAPEM, auth)
		if err != nil {
			return nil, err
		}
		rt = t
	}
	c, err := api.NewClient(&api.Config{
		Address: store.Address,
		HttpClient: &http.Client{Transport: capRT{rt}, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		MaxRetries:         0,
		Timeout:            FetchTimeout,
		DisableEnvironment: true,
		DisableRedirects:   true,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: vault client", secrets.ErrUnavailable)
	}
	c.ClearToken()
	c.SetNamespace(store.Namespace) // "" sends no header
	return c, nil
}

func transport(caPEM string, auth secrets.Auth) (*http.Transport, error) {
	var roots *x509.CertPool // nil: the system roots
	if caPEM != "" {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(caPEM)) {
			return nil, fmt.Errorf("%w: vault ca_pem", secrets.ErrUnavailable)
		}
	}
	dial := (&net.Dialer{Timeout: FetchTimeout}).DialContext
	if d, ok := auth.(dialer); ok {
		dial = d.DialContext
	}
	return &http.Transport{
		Proxy:             nil,
		DialContext:       dial,
		TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
		IdleConnTimeout:   90 * time.Second,
	}, nil
}

// sameLogin reports whether a and b agree on what the token and client
// depend on; a change means a new client and a new login.
func sameLogin(a, b secrets.Store) bool {
	return a.Address == b.Address && a.Namespace == b.Namespace && a.CAPEM == b.CAPEM &&
		a.AuthMethod == b.AuthMethod && maps.Equal(a.AuthConfig, b.AuthConfig)
}

// request is one call to Vault. read marks a read for the reference (KV read
// or mount lookup): there a 403 is errForbidden and a 404 ErrNotFound;
// lookup widens ErrNotFound to every 4xx but 429 (Ruling T6-d). Every other
// refusal is ErrUnavailable.
type request struct {
	op, method, path, token string
	query                   url.Values
	body                    map[string]any
	read, lookup            bool
}

// call sends r and decodes the answer. Errors carry only the operation and
// the status code or the transport error: never a body, a header, a token
// or Vault's error strings (Ruling G16).
func (e *entry) call(ctx context.Context, r request) (*api.Secret, error) {
	req := e.client.NewRequest(r.method, "/v1/"+r.path)
	req.ClientToken = r.token
	if r.query != nil {
		req.Params = r.query
	}
	if r.body != nil {
		if err := req.SetJSONBody(r.body); err != nil {
			return nil, fmt.Errorf("%w: vault %s body", secrets.ErrUnavailable, r.op)
		}
	}
	resp, err := e.client.RawRequestWithContext(ctx, req)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	switch {
	case err != nil:
		return nil, requestErr(r, err)
	case resp.StatusCode >= http.StatusMultipleChoices: // a 3xx: redirects are never followed
		return nil, statusErr(r, resp.StatusCode)
	}
	s, err := api.ParseSecret(resp.Body)
	switch {
	case tooLarge(err):
		return nil, requestErr(r, err)
	case err != nil || s == nil:
		return nil, fmt.Errorf("%w: vault %s answer", secrets.ErrUnavailable, r.op)
	}
	return s, nil
}

// requestErr maps a failed request: an answer over maxAnswer, a Vault
// status, or a transport error.
func requestErr(r request, err error) error {
	var re *api.ResponseError
	switch {
	case tooLarge(err):
		return fmt.Errorf("%w: vault %s answer over 1 MiB", secrets.ErrNotFound, r.op)
	case errors.As(err, &re):
		return statusErr(r, re.StatusCode)
	}
	return fmt.Errorf("%w: vault %s: %v", secrets.ErrUnavailable, r.op, err)
}

func statusErr(r request, code int) error {
	switch {
	case r.read && code == http.StatusForbidden:
		return fmt.Errorf("%w: vault %s %w", secrets.ErrNotFound, r.op, errForbidden)
	case r.read && code == http.StatusNotFound,
		r.lookup && code >= 400 && code < 500 && code != http.StatusTooManyRequests: // e.g. 400 "no mount"
		return fmt.Errorf("%w: vault %s status %d", secrets.ErrNotFound, r.op, code)
	}
	return fmt.Errorf("%w: vault %s status %d", secrets.ErrUnavailable, r.op, code)
}

// capRT caps every answer body, error answers included, at maxAnswer bytes.
type capRT struct{ http.RoundTripper }

func (c capRT) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := c.RoundTripper.RoundTrip(r)
	if resp != nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, maxAnswer)
	}
	return resp, err
}

// tooLarge reports an answer over maxAnswer.
func tooLarge(err error) bool {
	var m *http.MaxBytesError
	return errors.As(err, &m)
}
