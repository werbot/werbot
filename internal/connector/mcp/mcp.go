// Package mcp registers the "mcp" resource type: an MCP server reached over
// Streamable HTTP through the gateway, one tool call per operation.
package mcp

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// TypeName is the registry name of the type.
const TypeName = "mcp"

// Authentication modes of a *mcpv1.Config toward the upstream server.
const (
	AuthNone      = "none"
	AuthHeaders   = "headers"
	AuthOAuth     = "oauth"
	AuthAssertion = "assertion"
	// MaxHeadersCredential bounds the JSON of a headers credential.
	MaxHeadersCredential = 8 << 10
)

// Limits of a *mcpv1.Config.
const (
	defaultPort    = 443
	maxURL         = 2048
	maxClientID    = 255
	maxScopes      = 32
	maxRules       = 100
	maxPattern     = 128
	maxRuleClasses = 7
	maxCAPEM       = 16384
)

var scopeRe = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]{1,128}$`)

func init() {
	connector.Register(connector.Type{
		Name:         TypeName,
		Category:     connector.CategoryApplications,
		NewConfig:    func() proto.Message { return &mcpv1.Config{} },
		Validate:     Validate,
		Credentials:  []connector.CredentialKind{connector.CredentialHeaders, connector.CredentialOAuthClientSecret},
		Actions:      []string{"mcp.connect", "mcp.call"},
		Level:        "L3",
		Kinds:        []connector.Kind{connector.KindStream},
		Recorded:     []connector.Kind{connector.KindStream},
		RecordFormat: connector.RecordQuerylog,
		Endpoint:     Endpoint,
	})
}

// Endpoint is the host and port of the url of a validated *mcpv1.Config;
// no port means 443.
func Endpoint(m proto.Message) connector.Endpoint {
	u, _ := url.Parse(m.(*mcpv1.Config).GetUrl()) // Validate parsed it
	port, _ := strconv.ParseUint(u.Port(), 10, 16)
	return connector.HostPortEndpoint(u.Hostname(), uint32(port), defaultPort)
}

// Validate checks a *mcpv1.Config and sets auth_mode "" to none. The error
// names the invalid field.
func Validate(m proto.Message) error {
	c, ok := m.(*mcpv1.Config)
	if !ok {
		return fmt.Errorf("mcp: unexpected config type %T", m)
	}
	if !validURL(c.GetUrl()) {
		return errors.New("mcp: url must be an https URL")
	}
	if c.GetAuthMode() == "" {
		c.AuthMode = AuthNone
	}
	if !slices.Contains([]string{AuthNone, AuthHeaders, AuthOAuth, AuthAssertion}, c.GetAuthMode()) {
		return errors.New("mcp: invalid auth_mode")
	}
	if err := validateOAuth(c); err != nil {
		return err
	}
	if err := validateAssertion(c); err != nil {
		return err
	}
	if err := validateToolClasses(c.GetToolClasses()); err != nil {
		return err
	}
	if len(c.GetCaPem()) > maxCAPEM || !connector.ValidCAPEM(c.GetCaPem(), false) {
		return errors.New("mcp: invalid ca_pem")
	}
	return nil
}

// validURL reports whether s is an https URL of at most 2048 bytes with a
// valid host and port, without userinfo or fragment.
func validURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || len(s) > maxURL || strings.Contains(s, "#") {
		return false
	}
	return u.Scheme == "https" && u.User == nil && connector.ValidHost(u.Hostname()) && validPort(u.Port())
}

// validPort reports whether p is empty or a port from 1 to 65535.
func validPort(p string) bool {
	if p == "" {
		return true
	}
	n, err := strconv.ParseUint(p, 10, 16)
	return err == nil && n > 0
}

// validateOAuth checks oauth_client_id (≤ 255 bytes) and oauth_scopes (≤ 32
// tokens); both are set only in oauth mode.
func validateOAuth(c *mcpv1.Config) error {
	if c.GetAuthMode() != AuthOAuth && (c.GetOauthClientId() != "" || len(c.GetOauthScopes()) > 0) {
		return errors.New("mcp: oauth_client_id and oauth_scopes need auth_mode oauth")
	}
	if len(c.GetOauthClientId()) > maxClientID {
		return errors.New("mcp: invalid oauth_client_id")
	}
	if len(c.GetOauthScopes()) > maxScopes || slices.ContainsFunc(c.GetOauthScopes(), func(s string) bool { return !scopeRe.MatchString(s) }) {
		return errors.New("mcp: invalid oauth_scopes")
	}
	return nil
}

// validateAssertion checks assertion_audience: at most 2048 bytes, set only
// in assertion mode. An empty one stays empty (Audience resolves it).
func validateAssertion(c *mcpv1.Config) error {
	if c.GetAuthMode() != AuthAssertion && c.GetAssertionAudience() != "" {
		return errors.New("mcp: assertion_audience needs auth_mode assertion")
	}
	if len(c.GetAssertionAudience()) > maxURL {
		return errors.New("mcp: invalid assertion_audience")
	}
	return nil
}

// Audience is the aud of X-Werbot-Assertion: assertion_audience, or the
// current url when it is empty, so the default follows a url change.
func Audience(c *mcpv1.Config) string {
	if a := c.GetAssertionAudience(); a != "" {
		return a
	}
	return c.GetUrl()
}

// validateToolClasses checks at most 100 rules: a path.Match pattern of 1–128
// bytes and 1–7 command classes each.
func validateToolClasses(rules []*mcpv1.ToolClassRule) error {
	if len(rules) > maxRules {
		return errors.New("mcp: at most 100 tool_classes")
	}
	for i, r := range rules {
		p := r.GetPattern()
		if _, err := path.Match(p, ""); err != nil || p == "" || len(p) > maxPattern {
			return fmt.Errorf("mcp: tool_classes %d: invalid pattern", i)
		}
		cs := r.GetClasses()
		if len(cs) == 0 || len(cs) > maxRuleClasses || slices.ContainsFunc(cs, func(c string) bool { return !shellclass.Valid(shellclass.Class(c)) }) {
			return fmt.Errorf("mcp: tool_classes %d: invalid classes", i)
		}
	}
	return nil
}
