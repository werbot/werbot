// Package site registers the "site" resource type: a web application reached
// through the apps domain of its pool.
package site

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector"
)

// TypeName is the registry name of the type.
const TypeName = "site"

// Schemes of an upstream.
const (
	SchemeHTTPS = "https"
	SchemeHTTP  = "http"
	SchemeH2C   = "h2c"
)

// Limits of a credential value.
const (
	MaxCookieCredential = 4096
	MaxBasicCredential  = 2048
)

const (
	maxUpstream    = 2048
	maxCAPEM       = 16384
	maxUsername    = 256
	maxPassword    = 1024
	maxCookiePairs = 32
)

// cookiePrefixes (lowercase) start the names of the cookies the gateway owns.
var cookiePrefixes = []string{"__host-werbot", "__secure-werbot", "werbot"}

// ReservedCookieName reports whether a cookie name starts like a Werbot
// cookie, ignoring case: such a cookie is the gateway's, never a
// credential's, a client's to the upstream or the upstream's to the browser.
func ReservedCookieName(name string) bool {
	name = strings.ToLower(name)
	return slices.ContainsFunc(cookiePrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

var slugRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func init() {
	kinds := []connector.Kind{connector.KindHTTP, connector.KindStream}
	connector.Register(connector.Type{
		Name:         TypeName,
		Category:     connector.CategoryApplications,
		NewConfig:    func() proto.Message { return &sitev1.Config{} },
		Validate:     Validate,
		Credentials:  []connector.CredentialKind{connector.CredentialBasic, connector.CredentialAPIKey, connector.CredentialHeaders, connector.CredentialCookie, connector.CredentialClientCert},
		Actions:      []string{"site.connect", "site.query"},
		Level:        "L3",
		Kinds:        kinds,
		Recorded:     kinds,
		RecordFormat: connector.RecordQuerylog,
		Endpoint:     Endpoint,
		// Every request is checked at L3, so agents need no read-only account.
		AgentPrimary: true,
		QueryContext: map[string]string{
			"method": "String", "host": "String", "path": "String", "raw_path": "String", "query_keys": "Set<String>",
			"content_type": "String", "content_length": "Long", "is_websocket": "Bool", "grpc_method": "String",
		},
	})
}

// Endpoint is the host and port of the upstream of a validated *sitev1.Config.
func Endpoint(m proto.Message) connector.Endpoint {
	u, _ := Upstream(m.(*sitev1.Config)) // Validate parsed it
	port, _ := strconv.ParseUint(u.Port(), 10, 16)
	return connector.HostPortEndpoint(u.Hostname(), uint32(port), 0)
}

// Upstream parses the upstream of c; the port of the result is explicit
// (443 for https, 80 for http and h2c). The error never echoes the input.
func Upstream(c *sitev1.Config) (*url.URL, error) {
	s := c.GetUpstream()
	bad := errors.New("site: upstream must be https://, http:// or h2c:// with a host and no userinfo, query or fragment")
	if s == "" || len(s) > maxUpstream || strings.ContainsAny(s, "?#") {
		return nil, bad
	}
	u, err := url.Parse(s)
	if err != nil || u.User != nil || !connector.ValidHost(u.Hostname()) {
		return nil, bad
	}
	def := DefaultPort(u.Scheme)
	port := cmp.Or(u.Port(), def)
	if n, err := strconv.ParseUint(port, 10, 16); def == "" || err != nil || n == 0 {
		return nil, bad
	}
	u.Host = net.JoinHostPort(u.Hostname(), port)
	return u, nil
}

// DefaultPort is the port of scheme without one: 443 for https, 80 for http
// and h2c; "" for an unknown scheme.
func DefaultPort(scheme string) string {
	switch scheme {
	case SchemeHTTPS:
		return "443"
	case SchemeHTTP, SchemeH2C:
		return "80"
	}
	return ""
}

// Validate checks a *sitev1.Config. The error names the invalid field.
func Validate(m proto.Message) error {
	c, ok := m.(*sitev1.Config)
	if !ok {
		return fmt.Errorf("site: unexpected config type %T", m)
	}
	u, err := Upstream(c)
	if err != nil {
		return err
	}
	if err := validateTLS(c, u.Scheme); err != nil {
		return err
	}
	if c.GetSlug() != "" && !slugRe.MatchString(c.GetSlug()) {
		return errors.New("site: invalid slug")
	}
	if err := validatePreset(c); err != nil {
		return err
	}
	return validateClaims(c)
}

// Subdomain is the label of the resource under the apps domain: the slug,
// else name. A name that is no DNS label is refused, never normalised: the
// error asks for an explicit slug.
func Subdomain(c *sitev1.Config, name string) (string, error) {
	label := cmp.Or(c.GetSlug(), name)
	if !slugRe.MatchString(label) {
		return "", errors.New("site: the resource name is not a valid subdomain, set slug")
	}
	return label, nil
}

// validateTLS checks ca_pem and tls_skip_verify: https only, never together.
func validateTLS(c *sitev1.Config, scheme string) error {
	if (c.GetCaPem() != "" || c.GetTlsSkipVerify()) && scheme != SchemeHTTPS {
		return errors.New("site: ca_pem and tls_skip_verify need an https upstream")
	}
	if c.GetCaPem() != "" && c.GetTlsSkipVerify() {
		return errors.New("site: ca_pem and tls_skip_verify exclude each other")
	}
	if len(c.GetCaPem()) > maxCAPEM || !connector.ValidCAPEM(c.GetCaPem(), false) {
		return errors.New("site: invalid ca_pem")
	}
	return nil
}

// validateClaims checks jwt_claims: a subset of {email, groups}, each once,
// only where the assertion is sent.
func validateClaims(c *sitev1.Config) error {
	claims := c.GetJwtClaims()
	if len(claims) > 0 && !UsesJWT(c) {
		return errors.New("site: jwt_claims need jwt")
	}
	for i, cl := range claims {
		if (cl != "email" && cl != "groups") || slices.Contains(claims[:i], cl) {
			return errors.New("site: invalid jwt_claims")
		}
	}
	return nil
}

// Basic is the value of a basic credential.
type Basic struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// ParseBasic decodes and checks a basic credential: JSON {username,
// password}, the username 1–256 bytes without ':' or control characters, the
// password up to 1024 bytes without CR, LF or NUL, the whole at most 2048
// bytes. The errors never echo the value.
func ParseBasic(v []byte) (Basic, error) {
	bad := errors.New("site: invalid basic credential")
	if len(v) > MaxBasicCredential {
		return Basic{}, bad
	}
	var b Basic
	if err := strictJSON(v, &b); err != nil {
		return Basic{}, bad
	}
	if n := len(b.Username); n == 0 || n > maxUsername || len(b.Password) > maxPassword ||
		strings.ContainsFunc(b.Username, func(r rune) bool { return r == ':' || unicode.IsControl(r) }) ||
		strings.ContainsAny(b.Password, "\r\n\x00") {
		return Basic{}, bad
	}
	return b, nil
}

// ParseCookie decodes and checks a cookie credential: a Cookie header value
// of 1–32 name=value pairs, at most 4096 bytes, no name that starts like a
// Werbot cookie (case-insensitive). The errors never echo the value.
func ParseCookie(v []byte) ([]*http.Cookie, error) {
	if len(v) > MaxCookieCredential {
		return nil, errors.New("site: cookie is longer than 4096 bytes")
	}
	cookies, err := http.ParseCookie(string(v))
	if err != nil || len(cookies) == 0 || len(cookies) > maxCookiePairs {
		return nil, errors.New("site: cookie must have 1 to 32 name=value pairs")
	}
	for _, c := range cookies {
		if ReservedCookieName(c.Name) {
			return nil, errors.New("site: cookie name is reserved")
		}
	}
	return cookies, nil
}

// strictJSON decodes exactly one JSON value without unknown fields.
func strictJSON(v []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(v))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if err := d.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
