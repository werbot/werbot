package secrets

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/sdk/secrets"
)

// testCA signs the workload certificates of fakeControl.
var testCA = sync.OnceValue(func() *ecdsa.PrivateKey {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return k
})

// IssueWorkloadCert signs the CSR's key for an hour, as the server does
// (NotBefore a minute back), after certDelay unless ctx ends first; certErr
// fails it.
func (c *fakeControl) IssueWorkloadCert(ctx context.Context, _ uuid.UUID, csrDER []byte) ([]byte, time.Time, error) {
	c.mu.Lock()
	c.csrs = append(c.csrs, csrDER)
	err, delay, other := c.certErr, c.certDelay, c.otherKey
	c.mu.Unlock()
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return nil, time.Time{}, ctx.Err()
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, time.Time{}, err
	}
	now := time.Now().Truncate(time.Second)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "gateway:test"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	pub := csr.PublicKey
	if other {
		pub = &testCA().PublicKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, pub, testCA())
	if err != nil {
		return nil, time.Time{}, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), tpl.NotAfter, nil
}

func (c *fakeControl) csrCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.csrs)
}

// Login takes the material from the kind's methods: a JWT, the stored
// secret, the pod token or nothing for a certificate.
func TestHostAuthByMaterial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, []byte("sa-token\n"), 0o600))
	old := serviceAccountTokenPath
	serviceAccountTokenPath = path
	t.Cleanup(func() { serviceAccountTokenPath = old })
	store := func(method string) secrets.Store {
		return secrets.Store{ID: uuid.New(), Kind: "plain", AuthMethod: method}
	}
	ctl := &fakeControl{jwt: "workload-jwt", exp: time.Now().Add(5 * time.Minute), secret: "stored-secret"}
	a := &hostAuth{ctl: ctl, podToken: true}

	st := store("oidc")
	m, ttl, err := a.Login(t.Context(), st)
	require.NoError(t, err)
	assert.Equal(t, "workload-jwt", m)
	assert.InDelta(t, 5*time.Minute, ttl, float64(5*time.Second))
	assert.Equal(t, []uuid.UUID{st.ID}, ctl.jwtCalls)

	st = store("key")
	m, _, err = a.Login(t.Context(), st)
	require.NoError(t, err)
	assert.Equal(t, "stored-secret", m)
	assert.Equal(t, []uuid.UUID{st.ID}, ctl.authCalls)

	m, _, err = a.Login(t.Context(), store("sa"))
	require.NoError(t, err)
	assert.Equal(t, "sa-token", m)

	m, ttl, err = a.Login(t.Context(), store("cert"))
	require.NoError(t, err)
	assert.Empty(t, m)
	assert.Zero(t, ttl)

	for _, method := range []string{"jwt", "approle", "kubernetes", ""} {
		m, _, err = a.Login(t.Context(), store(method))
		require.ErrorIs(t, err, secrets.ErrUnavailable, "a vault method is not a method of this kind: "+method)
		assert.Empty(t, m)
	}
	assert.Len(t, ctl.jwtCalls, 1)
	assert.Len(t, ctl.authCalls, 1)
	assert.Zero(t, ctl.csrCount(), "a cert login asks for nothing")

	tok, exp, err := a.JWT(t.Context(), store("oidc"))
	require.NoError(t, err)
	assert.Equal(t, "workload-jwt", tok)
	assert.Equal(t, ctl.exp, exp)
	ctl.err = errControl
	_, _, err = a.JWT(t.Context(), store("oidc"))
	require.ErrorIs(t, err, secrets.ErrUnavailable)
	assert.NotContains(t, err.Error(), errControl.Error())
}

// The client certificate is cached per store until 2/3 of its lifetime,
// under one P-256 key; cold concurrent calls share one RPC; an error is
// not cached; a store that leaves the snapshot loses its entry.
func TestWorkloadCertificateCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newKindResolver(licensed, snapshotStore("pl", "plain"))
		ctl, a := r.ctl, r.auth
		st := r.stores["pl"]

		c1, err := a.Certificate(t.Context(), st)
		require.NoError(t, err)
		require.Equal(t, 1, ctl.csrCount())
		key, ok := c1.PrivateKey.(*ecdsa.PrivateKey)
		require.True(t, ok)
		assert.Equal(t, elliptic.P256(), key.Curve)
		assert.True(t, key.PublicKey.Equal(c1.Leaf.PublicKey))
		csr, err := x509.ParseCertificateRequest(ctl.csrs[0])
		require.NoError(t, err)
		assert.Empty(t, csr.Subject.String(), "the CSR has no subject")

		time.Sleep(39 * time.Minute)
		c2, err := a.Certificate(t.Context(), st)
		require.NoError(t, err)
		assert.Same(t, c1.Leaf, c2.Leaf)
		assert.Equal(t, 1, ctl.csrCount())

		time.Sleep(2 * time.Minute)
		c3, err := a.Certificate(t.Context(), st)
		require.NoError(t, err)
		assert.Equal(t, 2, ctl.csrCount())
		assert.NotSame(t, c1.Leaf, c3.Leaf)
		assert.Same(t, key, c3.PrivateKey, "one key per process")

		other := snapshotStore("cold", "plain")
		r.Update([]*gatewayv1.SecretStore{snapshotStore("pl", "plain"), other})
		ctl.certDelay = time.Second
		var wg sync.WaitGroup
		certs := make([]tls.Certificate, 16)
		for i := range certs {
			wg.Go(func() { certs[i], _ = a.Certificate(t.Context(), r.stores["cold"]) })
		}
		wg.Wait()
		assert.Equal(t, 3, ctl.csrCount(), "16 cold calls, one RPC")
		for _, c := range certs {
			assert.Same(t, certs[0].Leaf, c.Leaf)
		}

		ctl.certDelay = 0
		cold := r.stores["cold"]
		r.Update([]*gatewayv1.SecretStore{snapshotStore("pl", "plain"), snapshotStore("x", "plain")}) // cold leaves
		_, err = a.Certificate(t.Context(), cold)
		require.NoError(t, err)
		assert.Equal(t, 4, ctl.csrCount(), "the entry of a store that left is dropped")

		ctl.certErr = errControl
		for range 2 {
			_, err = a.Certificate(t.Context(), r.stores["x"])
			require.ErrorIs(t, err, secrets.ErrUnavailable)
			assert.NotContains(t, err.Error(), errControl.Error())
		}
		assert.Equal(t, 6, ctl.csrCount(), "an error is not cached")
	})
}

// A certificate of another key than the gateway's is refused and not kept.
func TestWorkloadCertificateOtherKeyRefused(t *testing.T) {
	ctl := &fakeControl{otherKey: true}
	a := &hostAuth{ctl: ctl}
	st := secrets.Store{ID: uuid.New(), Kind: "plain", AuthMethod: "cert"}
	for range 2 {
		_, err := a.Certificate(t.Context(), st)
		require.ErrorIs(t, err, secrets.ErrUnavailable)
	}
	assert.Equal(t, 2, ctl.csrCount())
}

// A first caller that gives up does not fail the callers waiting for the
// same certificate request.
func TestWorkloadCertificateCancelledFirstCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctl := &fakeControl{certDelay: time.Second}
		a := &hostAuth{ctl: ctl}
		st := secrets.Store{ID: uuid.New(), Kind: "plain", AuthMethod: "cert"}
		first, cancel := context.WithCancel(t.Context())
		firstErr := make(chan error, 1)
		go func() {
			_, err := a.Certificate(first, st)
			firstErr <- err
		}()
		synctest.Wait()
		waiter := make(chan error, 1)
		go func() {
			_, err := a.Certificate(t.Context(), st)
			waiter <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-firstErr, secrets.ErrUnavailable)
		require.NoError(t, <-waiter, "the waiter gets the shared answer")
		assert.Equal(t, 1, ctl.csrCount())
	})
}
