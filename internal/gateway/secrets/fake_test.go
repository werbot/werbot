package secrets

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/secrets"
)

// fake is the "fake" provider: it serves value (or err), and records every
// Fetch, Ping and Forget. bare is a provider without the optional Ping and Forget.
var (
	fake = &fakeProvider{}
	bare = bareProvider{}
)

func TestMain(m *testing.M) {
	secrets.Register(fake)
	secrets.Register(bare)
	os.Exit(m.Run())
}

type fetchCall struct {
	store secrets.Store
	ref   secrets.Ref
	auth  secrets.Auth
}

type fakeProvider struct {
	mu        sync.Mutex
	value     []byte
	err       error
	pingErr   error
	during    func() // runs inside Fetch and Ping, without the lock
	fetches   []fetchCall
	pings     []secrets.Auth
	forgotten []uuid.UUID
}

func (*fakeProvider) Kind() string { return "fake" }

func (f *fakeProvider) Fetch(_ context.Context, st secrets.Store, ref secrets.Ref, a secrets.Auth) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches = append(f.fetches, fetchCall{st, ref, a})
	f.run()
	if f.err != nil {
		return nil, f.err
	}
	return bytes.Clone(f.value), nil
}

func (f *fakeProvider) Ping(_ context.Context, _ secrets.Store, a secrets.Auth) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings = append(f.pings, a)
	f.run()
	return f.pingErr
}

func (f *fakeProvider) Forget(id uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forgotten = append(f.forgotten, id)
}

// run calls during with f.mu released; the caller holds f.mu.
func (f *fakeProvider) run() {
	if d := f.during; d != nil {
		f.mu.Unlock()
		d()
		f.mu.Lock()
	}
}

// serve resets the recorded calls and sets what Fetch and Ping answer.
func (f *fakeProvider) serve(value string, err, pingErr error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.value, f.err, f.pingErr, f.during = []byte(value), err, pingErr, nil
	f.fetches, f.pings, f.forgotten = nil, nil, nil
}

func (f *fakeProvider) calls() ([]fetchCall, []secrets.Auth, []uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches, f.pings, f.forgotten
}

type bareProvider struct{}

func (bareProvider) Kind() string { return "bare" }

func (bareProvider) Fetch(context.Context, secrets.Store, secrets.Ref, secrets.Auth) ([]byte, error) {
	return []byte("bare"), nil
}

// fakeControl serves login material and records which RPC asked for which store.
type fakeControl struct {
	mu        sync.Mutex
	jwt       string
	exp       time.Time
	secret    string
	err       error
	jwtCalls  []uuid.UUID
	authCalls []uuid.UUID
	certErr   error         // IssueWorkloadCert fails with it
	certDelay time.Duration // IssueWorkloadCert sleeps first
	csrs      [][]byte      // the CSRs IssueWorkloadCert got
	otherKey  bool          // IssueWorkloadCert certifies another key than the CSR's
}

func (c *fakeControl) IssueWorkloadJWT(_ context.Context, id uuid.UUID) (string, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jwtCalls = append(c.jwtCalls, id)
	return c.jwt, c.exp, c.err
}

func (c *fakeControl) GetSecretStoreAuth(_ context.Context, id uuid.UUID) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authCalls = append(c.authCalls, id)
	return c.secret, c.err
}

// snapshotStore is a "fake" store named name offered to resources.
func snapshotStore(name, kind string, resources ...uuid.UUID) *gatewayv1.SecretStore {
	ids := make([]string, len(resources))
	for i, r := range resources {
		ids[i] = r.String()
	}
	return &gatewayv1.SecretStore{
		Id: uuid.NewString(), Name: name, Kind: kind, Address: "https://vault.example:8200",
		Namespace: "team-a", CaPem: "", KvMounts: map[string]int32{"secret": 2},
		AuthMethod: "jwt", AuthConfig: map[string]string{"role": "gw"}, ResourceIds: ids,
	}
}

func scrape(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}
