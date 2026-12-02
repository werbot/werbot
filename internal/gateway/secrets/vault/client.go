package vault

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openbao/openbao/api/v2"

	"github.com/werbot/werbot/sdk/secrets"
)

const maxNamespace = 256

var (
	mountRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	nsSegRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// maxAnswer caps a Vault answer body; a larger one is ErrNotFound, like a
// value over the value cap (Ruling T6-b).
const maxAnswer = 1 << 20

var (
	// errForbidden marks a 403 on a read: the token may be revoked, so Fetch
	// logs in once more before it reports ErrNotFound.
	errForbidden = errors.New("status 403")
	errTooLarge  = errors.New("answer over 1 MiB")
)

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
	if !validAddress(store.Address) || !validNamespace(store.Namespace) {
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

// validAddress: an http or https URL with a host and no userinfo; a unix://
// address would replace the dialer.
func validAddress(addr string) bool {
	u, err := url.Parse(addr)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

func validMount(m string) bool { return mountRe.MatchString(m) && m != "." && m != ".." }

// validNamespace: "" (none) or at most 256 bytes of "/"-separated segments,
// none empty, "." or "..".
func validNamespace(ns string) bool {
	if ns == "" {
		return true
	}
	if len(ns) > maxNamespace {
		return false
	}
	for seg := range strings.SplitSeq(ns, "/") {
		if !nsSegRe.MatchString(seg) || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// fingerprint identifies what the token and client depend on; a change
// means a new client and a new login.
func fingerprint(s secrets.Store) [sha256.Size]byte {
	h := sha256.New()
	for _, f := range []string{s.Address, s.Namespace, s.CAPEM, s.AuthMethod} {
		field(h, f)
	}
	for _, k := range slices.Sorted(maps.Keys(s.AuthConfig)) {
		field(h, k)
		field(h, s.AuthConfig[k])
	}
	return [sha256.Size]byte(h.Sum(nil))
}

func field(h hash.Hash, s string) {
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(s))))
	h.Write([]byte(s))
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
	case errors.Is(err, errTooLarge):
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
	case errors.Is(err, errTooLarge):
		return fmt.Errorf("%w: vault %s %w", secrets.ErrNotFound, r.op, errTooLarge)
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
		resp.Body = &capBody{Reader: io.LimitReader(resp.Body, maxAnswer+1), Closer: resp.Body}
	}
	return resp, err
}

// capBody fails with errTooLarge once more than maxAnswer bytes are read.
type capBody struct {
	io.Reader
	io.Closer
	n int64
}

func (b *capBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if b.n += int64(n); b.n > maxAnswer {
		return n, errTooLarge
	}
	return n, err
}
