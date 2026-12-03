package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Client ID Metadata Documents (draft-ietf-oauth-client-id-metadata-document):
// an MCP client's client_id is the https URL of its metadata document.
const (
	CIMDMaxBytes     = 16 << 10        // bytes of a document
	CIMDMinTTL       = 5 * time.Minute // cache lifetime bounds
	CIMDMaxTTL       = 24 * time.Hour
	CIMDFetchTimeout = 5 * time.Second
	ClientKindCLI    = "cli"  // werbot-cli
	ClientKindCIMD   = "cimd" // a client_id URL
	maxClientName    = 128    // characters
	maxRedirectURIs  = 10
)

// ClientMetadata is a resolved client: werbot-cli or a parsed document.
type ClientMetadata struct {
	ClientID, Kind, ClientName, ClientURI string
	RedirectURIs                          []string
}

// ClientResolver resolves clients and checks them against an organization.
type ClientResolver interface {
	// Resolve returns werbot-cli or the document of a client_id URL
	// (cached); any other id is apperr.ErrNotFound, a document that cannot
	// be fetched or is invalid apperr.ErrInvalidArgument.
	Resolve(ctx context.Context, clientID string) (*ClientMetadata, error)
	// Allowed reports whether orgID accepts clientID: werbot-cli always; a
	// URL client when the organization lists no domains or its host is a
	// listed domain or a subdomain of one; else apperr.ErrPermissionDenied.
	Allowed(ctx context.Context, orgID uuid.UUID, clientID string) error
}

var errClientIDURL = errors.New("client_id must be an https URL with a path and no userinfo, query, fragment or dot segments")

// ValidateClientIDURL parses a client_id URL: https, a host, a path other
// than "/", no userinfo, query, fragment or dot segments.
func ValidateClientIDURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || !plainHTTPS(u) || !plainPath(u) || strings.Contains(s, "#") {
		return nil, errClientIDURL
	}
	return u, nil
}

// plainHTTPS: an absolute https URL with a host and no userinfo.
func plainHTTPS(u *url.URL) bool {
	return u.Scheme == "https" && u.Host != "" && u.Hostname() != "" && u.User == nil && u.Opaque == ""
}

// plainPath: a path other than "/" without dot segments, no query or fragment.
func plainPath(u *url.URL) bool {
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path == "" || u.Path == "/" {
		return false
	}
	return !slices.ContainsFunc(strings.Split(u.Path, "/"), func(seg string) bool { return seg == "." || seg == ".." })
}

// cimdDocument is the part of a document the server reads. Secrets are
// only detected: a client with one is not a public client.
type cimdDocument struct {
	ClientID                string          `json:"client_id"`
	ClientName              string          `json:"client_name"`
	ClientURI               string          `json:"client_uri"`
	RedirectURIs            []string        `json:"redirect_uris"`
	TokenEndpointAuthMethod string          `json:"token_endpoint_auth_method"`
	ClientSecret            json.RawMessage `json:"client_secret"`
	ClientSecretExpiresAt   json.RawMessage `json:"client_secret_expires_at"`
}

// ParseCIMD checks the document body of clientID: a JSON object whose
// client_id is clientID, without a secret, with token_endpoint_auth_method
// empty or none, 1–10 redirect_uris (https, or http on 127.0.0.1, [::1] or
// localhost), client_name of at most 128 characters (empty: the host of
// clientID) and client_uri empty or https. Errors never repeat the body.
func ParseCIMD(clientID string, body []byte) (*ClientMetadata, error) {
	u, err := ValidateClientIDURL(clientID)
	if err != nil {
		return nil, err
	}
	var d cimdDocument
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, errors.New("client metadata: not a JSON document of the expected shape")
	}
	if err := d.check(clientID); err != nil {
		return nil, err
	}
	name := d.ClientName
	if name == "" {
		name = u.Hostname()
	}
	return &ClientMetadata{ClientID: clientID, Kind: ClientKindCIMD, ClientName: name, ClientURI: d.ClientURI, RedirectURIs: d.RedirectURIs}, nil
}

// check applies the document rules of ParseCIMD but the JSON shape.
func (d *cimdDocument) check(clientID string) error {
	switch {
	case d.ClientID != clientID:
		return errors.New("client metadata: client_id does not match the document URL")
	case len(d.ClientSecret) > 0 || len(d.ClientSecretExpiresAt) > 0:
		return errors.New("client metadata: a public client has no client_secret")
	case d.TokenEndpointAuthMethod != "" && d.TokenEndpointAuthMethod != "none":
		return errors.New("client metadata: token_endpoint_auth_method must be none")
	}
	return d.checkFields()
}

// checkFields: redirect_uris, client_name and client_uri.
func (d *cimdDocument) checkFields() error {
	switch {
	case len(d.RedirectURIs) < 1 || len(d.RedirectURIs) > maxRedirectURIs:
		return errors.New("client metadata: redirect_uris must list 1 to 10 URIs")
	case slices.ContainsFunc(d.RedirectURIs, func(r string) bool { return !validRedirect(r) }):
		return errors.New("client metadata: a redirect_uri is neither https nor loopback http")
	case utf8.RuneCountInString(d.ClientName) > maxClientName:
		return errors.New("client metadata: client_name is longer than 128 characters")
	case d.ClientURI != "" && !validClientURI(d.ClientURI):
		return errors.New("client metadata: client_uri must be https")
	}
	return nil
}

// validRedirect: https with a host, or http on a loopback name; never
// userinfo or a fragment.
func validRedirect(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.User != nil || u.Opaque != "" || strings.Contains(s, "#") {
		return false
	}
	h := u.Hostname()
	if u.Scheme == "https" {
		return h != ""
	}
	return u.Scheme == "http" && (h == "127.0.0.1" || h == "::1" || h == "localhost")
}

func validClientURI(s string) bool {
	u, err := url.Parse(s)
	return err == nil && plainHTTPS(u)
}

// redirectAllowed: uri is one of registered byte for byte, or, for an http
// loopback registration, equal to it but for the port (RFC 8252 §7.3).
func redirectAllowed(registered []string, uri string) bool {
	if slices.Contains(registered, uri) {
		return true
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "http" || !validRedirect(uri) {
		return false
	}
	return slices.ContainsFunc(registered, func(r string) bool {
		ru, err := url.Parse(r)
		return err == nil && ru.Scheme == "http" && ru.Hostname() == u.Hostname() &&
			ru.EscapedPath() == u.EscapedPath() && ru.RawQuery == u.RawQuery && ru.ForceQuery == u.ForceQuery
	})
}
