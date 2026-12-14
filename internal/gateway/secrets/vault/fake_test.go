package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/sdk/secrets"
)

const (
	material    = "login-material-marker" // the JWT, secret_id or static token a test Auth hands out
	secretValue = "secret-value-marker"   // the value stored at refMain
)

var refMain = secrets.Ref{Store: "main", Mount: "secret", Path: "app/db", Key: "password"}

// fakeVault is an in-memory OpenBao/Vault: logins on any auth/<mount>/login,
// token lookup and renewal, KV reads and the mount lookup. on overrides any
// "METHOD /path"; a read needs a live token, else 403.
type fakeVault struct {
	mu        sync.Mutex
	hits      map[string]int // "METHOD /path" → requests
	reqs      []seenReq      // every request in order
	kv        map[string]any // request path → "data" of the answer
	mounts    map[string]any // mount → "data" of sys/internal/ui/mounts/<mount>
	on        map[string]http.HandlerFunc
	tokens    map[string]time.Time // live token → expiry (zero: none)
	born      map[string]time.Time // token → login time
	lease     int                  // TTL of issued tokens in seconds, 0: none
	renewable bool
	maxTTL    time.Duration // renewals never pass login + maxTTL; 0: no limit
	issued    int
}

type seenReq struct {
	method, path, query, host string
	header                    http.Header
	body                      map[string]any
}

func newFake() *fakeVault {
	return &fakeVault{
		hits:   map[string]int{},
		kv:     map[string]any{"/v1/secret/data/app/db": map[string]any{"data": map[string]any{"password": secretValue}}},
		mounts: map[string]any{"secret": kvMount("secret", 2)},
		on:     map[string]http.HandlerFunc{},
		tokens: map[string]time.Time{material: {}}, // the token method's static token
		born:   map[string]time.Time{material: time.Now()},
	}
}

func (f *fakeVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if r.Body != nil { // an in-memory GET has none
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	key := r.Method + " " + r.URL.Path
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[key]++
	f.reqs = append(f.reqs, seenReq{r.Method, r.URL.Path, r.URL.RawQuery, r.Host, r.Header.Clone(), body})
	if h := f.on[key]; h != nil {
		h(w, r)
		return
	}
	switch p := r.URL.Path; {
	case strings.HasSuffix(p, "/login"):
		f.login(w)
	case p == "/v1/auth/token/lookup-self":
		f.lookup(w, r)
	case p == "/v1/auth/token/renew-self":
		f.renew(w, r)
	case !f.live(r):
		reply(w, http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
	case strings.HasPrefix(p, "/v1/sys/internal/ui/mounts/"):
		f.answer(w, f.mounts[strings.TrimPrefix(p, "/v1/sys/internal/ui/mounts/")])
	default:
		f.answer(w, f.kv[p])
	}
}

func (f *fakeVault) login(w http.ResponseWriter) {
	f.issued++
	tok := fmt.Sprintf("tok-%d", f.issued)
	f.born[tok] = time.Now()
	f.tokens[tok] = time.Time{}
	if f.lease > 0 {
		f.tokens[tok] = time.Now().Add(time.Duration(f.lease) * time.Second)
	}
	reply(w, http.StatusOK, map[string]any{"auth": map[string]any{"client_token": tok, "lease_duration": f.lease, "renewable": f.renewable}})
}

func (f *fakeVault) lookup(w http.ResponseWriter, r *http.Request) {
	if !f.live(r) {
		reply(w, http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
		return
	}
	reply(w, http.StatusOK, map[string]any{"data": map[string]any{"ttl": f.lease, "renewable": f.renewable}})
}

// renew extends a live token by lease, never past login + maxTTL.
func (f *fakeVault) renew(w http.ResponseWriter, r *http.Request) {
	tok := r.Header.Get("X-Vault-Token")
	if !f.live(r) {
		reply(w, http.StatusForbidden, map[string]any{"errors": []string{"permission denied"}})
		return
	}
	exp := time.Now().Add(time.Duration(f.lease) * time.Second)
	if limit := f.born[tok].Add(f.maxTTL); f.maxTTL > 0 && exp.After(limit) {
		exp = limit
	}
	f.tokens[tok] = exp
	left := int(time.Until(exp) / time.Second)
	reply(w, http.StatusOK, map[string]any{"auth": map[string]any{"client_token": tok, "lease_duration": left, "renewable": f.renewable}})
}

func (f *fakeVault) live(r *http.Request) bool {
	exp, ok := f.tokens[r.Header.Get("X-Vault-Token")]
	return ok && (exp.IsZero() || time.Now().Before(exp))
}

func (f *fakeVault) answer(w http.ResponseWriter, data any) {
	if data == nil {
		reply(w, http.StatusNotFound, map[string]any{"errors": []string{}})
		return
	}
	reply(w, http.StatusOK, map[string]any{"data": data})
}

// kvMount is the sys/internal/ui/mounts answer for a KV mount at name/.
func kvMount(name string, version int) map[string]any {
	return map[string]any{"type": "kv", "path": name + "/", "options": map[string]any{"version": fmt.Sprint(version)}}
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// count returns the requests seen for "METHOD /path".
func (f *fakeVault) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[key]
}

func (f *fakeVault) logins() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k, v := range f.hits {
		if strings.HasSuffix(k, "/login") {
			n += v
		}
	}
	return n
}

// total is the number of requests seen.
func (f *fakeVault) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeVault) requests() []seenReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenReq(nil), f.reqs...)
}

// set changes the fake under its lock.
func (f *fakeVault) set(fn func(f *fakeVault)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// memRT serves requests in memory by URL host; an unknown host is a refused
// connection. hosts records every host asked for.
type memRT struct {
	mu    sync.Mutex
	by    map[string]http.Handler
	hosts []string
}

func (m *memRT) RoundTrip(r *http.Request) (*http.Response, error) {
	m.mu.Lock()
	m.hosts = append(m.hosts, r.URL.Host)
	h := m.by[r.URL.Host]
	m.mu.Unlock()
	if h == nil {
		return nil, errors.New("connection refused")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (m *memRT) asked(host string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range m.hosts {
		if h == host {
			return true
		}
	}
	return false
}

// fakeAuth hands out material (or err) and counts its logins.
type fakeAuth struct {
	secrets.Implemented
	material string
	err      error
	calls    atomic.Int32
}

func (a *fakeAuth) Login(context.Context, secrets.Store) (string, time.Duration, error) {
	a.calls.Add(1)
	return a.material, time.Minute, a.err
}

// dialAuth is a fakeAuth with the optional dial hook of the gateway: it
// dials to (whatever address is asked) and records the asked addresses.
type dialAuth struct {
	fakeAuth
	to    string
	mu    sync.Mutex
	asked []string
}

func (a *dialAuth) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	a.mu.Lock()
	a.asked = append(a.asked, addr)
	a.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, network, a.to)
}

func (a *dialAuth) addrs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

// memProvider returns a provider whose requests to vault.test reach f in memory.
func memProvider(f http.Handler) (*Provider, *memRT) {
	rt := &memRT{by: map[string]http.Handler{"vault.test": f}}
	p := New()
	p.rt = rt
	return p, rt
}

func newStore(method string, cfg map[string]string) secrets.Store {
	return secrets.Store{
		ID: uuid.New(), Name: "main", Kind: "vault", Address: "http://vault.test",
		KVMounts: map[string]int{"secret": 2}, AuthMethod: method, AuthConfig: cfg,
	}
}

func jwtStore() secrets.Store { return newStore("jwt", map[string]string{"role": "gw"}) }

// noLeak fails the test when err carries the login material, the value or a token.
func noLeak(t testing.TB, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if s := err.Error(); strings.Contains(s, material) || strings.Contains(s, secretValue) || strings.Contains(s, "tok-") {
		t.Fatal("a provider error carries login material, a token or the value")
	}
}
