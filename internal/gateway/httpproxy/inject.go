package httpproxy

import (
	"cmp"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/gateway"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// Injection modes.
const (
	modeNone    = "none"
	modeBasic   = "basic"
	modeBearer  = "bearer"
	modeHeaders = "headers"
	modeCookie  = "cookie"
)

// Injection is how the credential of a session reaches the upstream: Mode
// is none, basic, bearer, headers or cookie.
type Injection struct {
	Mode   string
	Secret gateway.Secret
}

// InjectionFor is the injection of a credential by its kind: basic as
// Basic, api_key as Bearer, headers and cookie as themselves; client_cert
// (sent in the TLS handshake, UpstreamTLS) and none as none.
func InjectionFor(s gateway.Secret) Injection {
	mode := modeNone
	switch connector.CredentialKind(s.Kind) {
	case connector.CredentialBasic:
		mode = modeBasic
	case connector.CredentialAPIKey:
		mode = modeBearer
	case connector.CredentialHeaders:
		mode = modeHeaders
	case connector.CredentialCookie:
		mode = modeCookie
	}
	return Injection{Mode: mode, Secret: s}
}

// injected is a parsed Injection: the headers it sets and the cookie
// pairs it puts in Cookie.
type injected struct {
	set     http.Header
	cookies []*http.Cookie
}

// prepare parses in once per session. The error never contains the value.
func (in Injection) prepare() (injected, error) {
	switch in.Mode {
	case modeNone, "":
		return injected{}, nil
	case modeCookie:
		cs, err := site.ParseCookie(in.Secret.Value)
		return injected{cookies: cs}, err
	}
	set, err := headersOf(in.Mode, in.Secret.Value)
	if err != nil {
		return injected{}, err
	}
	for k, vs := range set {
		if k == "" || strings.ContainsFunc(vs[0], func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return injected{}, errors.New("httpproxy: credential is not a valid header value")
		}
	}
	return injected{set: set}, nil
}

// headersOf are the headers a basic, bearer or headers credential v sets.
func headersOf(mode string, v []byte) (http.Header, error) {
	switch mode {
	case modeBasic:
		b, err := site.ParseBasic(v)
		if err != nil {
			return nil, err
		}
		return http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(b.Username+":"+b.Password))}}, nil
	case modeBearer:
		return http.Header{"Authorization": {"Bearer " + string(v)}}, nil
	case modeHeaders:
		var pairs map[string]string
		if json.Unmarshal(v, &pairs) != nil {
			return nil, errors.New("httpproxy: invalid headers credential")
		}
		h := http.Header{}
		for k, val := range pairs {
			h.Set(k, val)
		}
		return h, nil
	}
	return nil, fmt.Errorf("httpproxy: unknown injection mode %q", mode)
}

// setAssertion sets the assertion a in the header the application reads it
// from.
func (cfg *Config) setAssertion(h http.Header, a string) {
	name := cmp.Or(cfg.JWTHeader, AssertionHeader)
	if name == "Authorization" {
		a = "Bearer " + a
	}
	h.Set(name, a)
}

// UpstreamTLS is the TLS configuration of the upstream u: verified
// against caPEM (the system roots when empty) and the host of u, or not
// verified with skipVerify; a client_cert credential s is presented. nil
// for a plain upstream, which cannot take a client certificate.
func UpstreamTLS(u *url.URL, caPEM string, skipVerify bool, s gateway.Secret) (*tls.Config, error) {
	var cert []byte
	if connector.CredentialKind(s.Kind) == connector.CredentialClientCert {
		cert = s.Value
	}
	mode := "verify-full"
	if u.Scheme != site.SchemeHTTPS {
		mode = "disable"
	}
	tc, err := sdkgw.ClientTLS(mode, caPEM, u.Hostname(), cert)
	if err != nil {
		return nil, fmt.Errorf("httpproxy: upstream tls: %w", err)
	}
	if tc != nil && skipVerify {
		tc.InsecureSkipVerify = true //nolint:gosec // the resource's tls_skip_verify (site.Validate: https only, never with ca_pem)
	}
	return tc, nil
}
