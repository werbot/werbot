package gateway

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/secrets"
	sdksecrets "github.com/werbot/werbot/sdk/secrets"
)

// The test markers of a resolved value and of login material; tests never print them.
const (
	valueMarker    = "s3cr3t-marker"
	jwtMarker      = "jwt-marker"
	secretIDMarker = "secret-id-marker"
	testRef        = "vault://main/secret/app#password"
)

func init() { sdksecrets.Register(storeProvider{}) }

// storeFakes holds the behaviour of each test store by id: tests run in
// parallel on the one registered provider.
var storeFakes sync.Map // uuid.UUID -> *storeFake

// storeFake is one test store: Fetch returns value or err, Ping pingErr.
// dial makes Fetch connect to the store address through the auth's dialer first.
type storeFake struct {
	mu             sync.Mutex
	value          []byte
	err, pingErr   error
	dial           bool
	fetches, pings int
	refs           []sdksecrets.Ref
}

func (f *storeFake) set(fn func(*storeFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *storeFake) counts() (fetches, pings int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches, f.pings
}

// storeProvider is the "gwfake" provider of the gateway tests. Every Fetch
// logs in (the material is jwtMarker) like a provider without a token.
type storeProvider struct{}

func (storeProvider) Kind() string { return "gwfake" }

func (storeProvider) Fetch(ctx context.Context, st sdksecrets.Store, ref sdksecrets.Ref, auth sdksecrets.Auth) ([]byte, error) {
	f := fakeOf(st.ID)
	if _, _, err := auth.Login(ctx, st); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches, f.refs = f.fetches+1, append(f.refs, ref)
	if f.dial {
		if err := dialStore(ctx, st, auth); err != nil {
			return nil, err
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	return bytes.Clone(f.value), nil
}

func (storeProvider) Ping(_ context.Context, st sdksecrets.Store, _ sdksecrets.Auth) error {
	f := fakeOf(st.ID)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pings++
	return f.pingErr
}

// dialStore connects to the store address through the dialer the auth offers.
func dialStore(ctx context.Context, st sdksecrets.Store, auth sdksecrets.Auth) error {
	d, ok := auth.(interface {
		DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	})
	if !ok {
		return sdksecrets.ErrUnavailable
	}
	u, err := url.Parse(st.Address)
	if err != nil {
		return sdksecrets.ErrUnavailable
	}
	c, err := d.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return err
	}
	return c.Close()
}

func fakeOf(id uuid.UUID) *storeFake {
	f, _ := storeFakes.Load(id)
	return f.(*storeFake)
}

// testStore is a gwfake store "main" whose fetches return value; its
// snapshot form offers it to resources.
func testStore(t testing.TB, value string, resources ...uuid.UUID) (*gatewayv1.SecretStore, *storeFake) {
	t.Helper()
	id := uuid.New()
	f := &storeFake{value: []byte(value)}
	storeFakes.Store(id, f)
	t.Cleanup(func() { storeFakes.Delete(id) })
	st := &gatewayv1.SecretStore{Id: id.String(), Name: "main", Kind: "gwfake", Address: "https://vault.example:8200", AuthMethod: "jwt"}
	for _, r := range resources {
		st.ResourceIds = append(st.ResourceIds, r.String())
	}
	return st, f
}

// withStore makes p resolve references against a store "main" returning value.
func withStore(t testing.TB, p *Pipeline, value string, resources ...uuid.UUID) *storeFake {
	t.Helper()
	st, f := testStore(t, value, resources...)
	p.resolver.Update([]*gatewayv1.SecretStore{st})
	return f
}

// IssueWorkloadJWT of the plain fake: jwtMarker for an hour.
func (*fakeControl) IssueWorkloadJWT(context.Context, uuid.UUID) (string, time.Time, error) {
	return jwtMarker, time.Now().Add(time.Hour), nil
}

// IssueWorkloadCert of the plain fake: no certificate.
func (*fakeControl) IssueWorkloadCert(context.Context, uuid.UUID, []byte) ([]byte, time.Time, error) {
	return nil, time.Time{}, sdksecrets.ErrUnavailable
}

// GetSecretStoreAuth of the plain fake: secretIDMarker.
func (*fakeControl) GetSecretStoreAuth(context.Context, uuid.UUID) (string, error) {
	return secretIDMarker, nil
}

// refControl answers StartSession and GetWriteCredential with a credential
// reference of kind instead of a value, as the server does for a ref.
type refControl struct {
	*fakeControl
	kind, ref string
}

func (c *refControl) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes, paths []string, args startArgs) (uuid.UUID, Secret, error) {
	id, _, err := c.fakeControl.StartSession(ctx, userID, resourceID, ip, kind, target, command, classes, paths, args)
	return id, Secret{Kind: c.kind, ref: c.ref}, err
}

func (c *refControl) GetWriteCredential(context.Context, uuid.UUID, string, [32]byte) (Secret, error) {
	return Secret{Kind: c.kind, ref: c.ref}, nil
}

func (c *refControl) GetProbeCredential(context.Context, uuid.UUID, int64, string) (Secret, int64, error) {
	return Secret{Kind: c.kind, ref: c.ref}, 7, nil
}

// useRef makes p's control plane hand out ref (kind password) and p resolve
// it against a store "main" returning value.
func useRef(t testing.TB, p *Pipeline, f *fakeControl, ref, value string) *storeFake {
	t.Helper()
	p.ctl = &refControl{fakeControl: f, kind: "password", ref: ref}
	return withStore(t, p, value)
}

// fetchOf is a fetch of mount "secret".
func fetchOf(store, path string, version int, refusal string) secrets.Fetch {
	return secrets.Fetch{Store: store, Mount: "secret", Path: path, Version: version, Error: refusal}
}
