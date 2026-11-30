// Package mcptest holds test doubles of mcp upstreams: an OAuth
// authorization server with its protected resource.
package mcptest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// AuthConfig switches the behaviour of an AuthServer.
type AuthConfig struct {
	PRM          bool     // serve protected resource metadata at <url>/.well-known/oauth-protected-resource/mcp
	PRMResource  string   // its resource ("" → ResourceURL)
	PRMServer    string   // its authorization server ("" → URL)
	Scopes       []string // its scopes_supported
	NoMetadata   bool     // authorization server metadata answers 404
	Redirect     bool     // authorization server metadata answers 302 to a valid copy
	RegRedirect  bool     // registration answers 307 to a working copy
	Issuer       string   // metadata issuer ("" → URL)
	Methods      []string // code_challenge_methods_supported (nil → ["S256"])
	AuthMethods  []string // token_endpoint_auth_methods_supported
	CIMD         bool     // client_id_metadata_document_supported
	DCR          bool     // registration_endpoint
	DCRSecret    bool     // registration issues a client_secret
	DCRStatus    int      // registration fails with this status and a body containing BodyMarker
	IssParam     bool     // authorization_response_iss_parameter_supported; /authorize adds iss
	InvalidGrant bool     // refresh_token grants answer invalid_grant
	KeepRefresh  bool     // refresh_token grants issue no new refresh token; the old one stays valid
	TokenDown    bool     // the token endpoint answers 503
	OnToken      func()   // runs after a token answer is written, before it is sent
	ExpiresIn    int      // token lifetime in seconds (0 → 3600)
	RedirectURIs []string // the redirect URIs of clients not registered dynamically (oauth_client_id, CIMD)
	TokenDelay   time.Duration
}

// BodyMarker is in the body of a failed registration.
const BodyMarker = "mcptest-registration-body"

// Request is one request the server received.
type Request struct {
	Method, Path, Authorization string
	Form                        url.Values
	Body                        []byte
}

type grant struct{ clientID, redirectURI, challenge, resource, scope string }

// AuthServer is an authorization server on 127.0.0.1 (TLS) that also serves
// the protected resource metadata of ResourceURL. /authorize approves at
// once; tokens start with "mcptest-at-" and "mcptest-rt-".
type AuthServer struct {
	*httptest.Server
	mu        sync.Mutex
	cfg       AuthConfig
	log       []Request
	codes     map[string]grant
	clients   map[string][]string // redirect URIs by client_id of dynamically registered clients
	refresh   map[string]grant
	inflight  int
	maxTokens int
}

// NewAuthServer starts an AuthServer with PRM on; it closes with t.
func NewAuthServer(t testing.TB) *AuthServer {
	a := &AuthServer{cfg: AuthConfig{PRM: true}, codes: map[string]grant{}, clients: map[string][]string{}, refresh: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", a.prm)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", a.metadata)
	mux.HandleFunc("GET /copy/.well-known/oauth-authorization-server", a.metadata)
	mux.HandleFunc("GET /authorize", a.authorize)
	mux.HandleFunc("POST /token", a.token)
	mux.HandleFunc("POST /register", a.register)
	mux.HandleFunc("POST /copy/register", a.register)
	a.Server = httptest.NewTLSServer(a.record(mux))
	t.Cleanup(a.Close)
	return a
}

// ResourceURL is the url of the mcp resource the server protects.
func (a *AuthServer) ResourceURL() string { return a.URL + "/mcp" }

// Set changes the configuration.
func (a *AuthServer) Set(f func(*AuthConfig)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(&a.cfg)
}

// Requests returns the requests received so far.
func (a *AuthServer) Requests() []Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Request(nil), a.log...)
}

// Paths returns how many requests each path received.
func (a *AuthServer) Paths() map[string]int {
	out := map[string]int{}
	for _, r := range a.Requests() {
		out[r.Path]++
	}
	return out
}

// MaxConcurrentTokens is the most token requests the server handled at once.
func (a *AuthServer) MaxConcurrentTokens() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.maxTokens
}

func (a *AuthServer) config() AuthConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

func (a *AuthServer) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := Request{Method: r.Method, Path: r.URL.Path, Authorization: r.Header.Get("Authorization")}
		if strings.HasSuffix(r.URL.Path, "/register") {
			req.Body = readAll(r)
			r.Body = io.NopCloser(bytes.NewReader(req.Body))
		} else if r.ParseForm() == nil {
			req.Form = r.Form
		}
		a.mu.Lock()
		a.log = append(a.log, req)
		a.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func readAll(r *http.Request) []byte {
	var m json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&m)
	return m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func random(prefix string) string { return prefix + rand.Text() }

func (a *AuthServer) prm(w http.ResponseWriter, _ *http.Request) {
	c := a.config()
	if !c.PRM {
		http.NotFound(w, nil)
		return
	}
	res := c.PRMResource
	if res == "" {
		res = a.ResourceURL()
	}
	as := c.PRMServer
	if as == "" {
		as = a.URL
	}
	writeJSON(w, http.StatusOK, map[string]any{"resource": res, "authorization_servers": []string{as}, "scopes_supported": c.Scopes})
}

func (a *AuthServer) metadata(w http.ResponseWriter, r *http.Request) {
	c := a.config()
	switch {
	case c.NoMetadata:
		http.NotFound(w, r)
		return
	case c.Redirect && r.URL.Path == "/.well-known/oauth-authorization-server":
		http.Redirect(w, r, "/copy/.well-known/oauth-authorization-server", http.StatusFound)
		return
	}
	m := map[string]any{"issuer": a.URL, "authorization_endpoint": a.URL + "/authorize", "token_endpoint": a.URL + "/token",
		"response_types_supported": []string{"code"}, "code_challenge_methods_supported": []string{"S256"},
		"client_id_metadata_document_supported": c.CIMD, "authorization_response_iss_parameter_supported": c.IssParam}
	if c.Issuer != "" {
		m["issuer"] = c.Issuer
	}
	if c.Methods != nil {
		m["code_challenge_methods_supported"] = c.Methods
	}
	if c.AuthMethods != nil {
		m["token_endpoint_auth_methods_supported"] = c.AuthMethods
	}
	if c.DCR {
		m["registration_endpoint"] = a.URL + "/register"
	}
	writeJSON(w, http.StatusOK, m)
}

// authorize approves at once and redirects with a code to the redirect
// URI, which must be one registered for the client; another one is
// refused without a redirect (RFC 6749 §4.1.2.1).
func (a *AuthServer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		http.Error(w, "bad authorization request", http.StatusBadRequest)
		return
	}
	redirect, ok := a.registered(q.Get("client_id"), q.Get("redirect_uri"))
	if !ok {
		http.Error(w, "redirect_uri is not registered for the client", http.StatusBadRequest)
		return
	}
	code := random("code-")
	a.mu.Lock()
	a.codes[code] = grant{q.Get("client_id"), redirect, q.Get("code_challenge"), q.Get("resource"), q.Get("scope")}
	iss := a.cfg.IssParam
	a.mu.Unlock()
	back := url.Values{"code": {code}, "state": {q.Get("state")}}
	if iss {
		back.Set("iss", a.URL)
	}
	http.Redirect(w, r, redirect+"?"+back.Encode(), http.StatusFound)
}

// token answers authorization_code (PKCE checked) and refresh_token grants.
func (a *AuthServer) token(w http.ResponseWriter, r *http.Request) {
	c := a.config()
	a.mu.Lock()
	a.inflight++
	a.maxTokens = max(a.maxTokens, a.inflight)
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.inflight--; a.mu.Unlock() }()
	time.Sleep(c.TokenDelay)
	if c.TokenDown {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	g, ok := a.grant(r, c)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	exp := c.ExpiresIn
	if exp == 0 {
		exp = 3600
	}
	out := map[string]any{"access_token": random("mcptest-at-"), "token_type": "Bearer", "expires_in": exp, "scope": g.scope}
	if !c.KeepRefresh || r.PostForm.Get("grant_type") != "refresh_token" {
		rt := random("mcptest-rt-")
		a.mu.Lock()
		a.refresh[rt] = g
		a.mu.Unlock()
		out["refresh_token"] = rt
	}
	writeJSON(w, http.StatusOK, out)
	if c.OnToken != nil {
		c.OnToken()
	}
}

// grant checks the grant of a token request and consumes it.
func (a *AuthServer) grant(r *http.Request, c AuthConfig) (grant, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		g, ok := a.codes[r.PostForm.Get("code")]
		delete(a.codes, r.PostForm.Get("code"))
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		return g, ok && g.challenge == base64.RawURLEncoding.EncodeToString(sum[:]) &&
			g.redirectURI == r.PostForm.Get("redirect_uri") && g.clientID == r.PostForm.Get("client_id") &&
			g.resource == r.PostForm.Get("resource")
	case "refresh_token":
		return a.refreshGrant(r, c)
	}
	return grant{}, false
}

// refreshGrant checks a refresh_token grant; a.mu is held.
func (a *AuthServer) refreshGrant(r *http.Request, c AuthConfig) (grant, bool) {
	g, ok := a.refresh[r.PostForm.Get("refresh_token")]
	if !c.KeepRefresh {
		delete(a.refresh, r.PostForm.Get("refresh_token"))
	}
	return g, ok && !c.InvalidGrant && g.clientID == r.PostForm.Get("client_id") && g.resource == r.PostForm.Get("resource")
}
