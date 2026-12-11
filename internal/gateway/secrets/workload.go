package secrets

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/werbot/werbot/sdk/secrets"
)

// certCache keeps the workload certificate of each store until 2/3 of its
// lifetime, under one P-256 key per process made on first use. Cold calls
// for one store share one RPC; an error is not kept.
type certCache struct {
	keyOnce sync.Once
	key     *ecdsa.PrivateKey
	keyErr  error
	flight  singleflight.Group

	mu    sync.Mutex
	certs map[uuid.UUID]cachedCert
}

type cachedCert struct {
	cert  tls.Certificate
	renew time.Time
}

// Certificate returns a client certificate of the organization's workload
// CA for store, with its private key. Every failure is
// secrets.ErrUnavailable and never carries the cause's text.
func (a *hostAuth) Certificate(ctx context.Context, store secrets.Store) (tls.Certificate, error) {
	if c, ok := a.certs.get(store.ID); ok {
		return c, nil
	}
	// The shared request outlives a caller that gives up: the waiters still
	// get its answer (the tunnel's call timeout bounds it).
	shared := context.WithoutCancel(ctx)
	ch := a.certs.flight.DoChan(store.ID.String(), func() (any, error) {
		c, err := a.issueCert(shared, store)
		if err == nil {
			a.certs.put(store.ID, c)
		}
		return c, err
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return tls.Certificate{}, loginFailed("workload certificate")
		}
		return res.Val.(tls.Certificate), nil //nolint:forcetypeassert // the func above returns one
	case <-ctx.Done():
		return tls.Certificate{}, loginFailed("workload certificate")
	}
}

// issueCert sends a CSR of the process key without subject and checks that
// the answer certifies that key.
func (a *hostAuth) issueCert(ctx context.Context, store secrets.Store) (tls.Certificate, error) {
	key, err := a.certs.privateKey()
	if err != nil {
		return tls.Certificate{}, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM, _, err := a.ctl.IssueWorkloadCert(ctx, store.ID, csr)
	if err != nil {
		return tls.Certificate{}, err
	}
	b, _ := pem.Decode(certPEM)
	if b == nil || b.Type != "CERTIFICATE" {
		return tls.Certificate{}, errors.New("workload certificate: not a PEM certificate")
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return tls.Certificate{}, err
	}
	if !key.PublicKey.Equal(leaf.PublicKey) {
		return tls.Certificate{}, errors.New("workload certificate: another key")
	}
	return tls.Certificate{Certificate: [][]byte{b.Bytes}, PrivateKey: key, Leaf: leaf}, nil
}

func (c *certCache) privateKey() (*ecdsa.PrivateKey, error) {
	c.keyOnce.Do(func() { c.key, c.keyErr = ecdsa.GenerateKey(elliptic.P256(), rand.Reader) })
	return c.key, c.keyErr
}

// get returns the certificate of id before its renewal time.
func (c *certCache) get(id uuid.UUID) (tls.Certificate, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.certs[id]
	if !ok || !time.Now().Before(e.renew) {
		return tls.Certificate{}, false
	}
	return e.cert, true
}

// put keeps cert until NotBefore + 2/3 of its lifetime.
func (c *certCache) put(id uuid.UUID, cert tls.Certificate) {
	life := cert.Leaf.NotAfter.Sub(cert.Leaf.NotBefore)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.certs == nil {
		c.certs = map[uuid.UUID]cachedCert{}
	}
	c.certs[id] = cachedCert{cert: cert, renew: cert.Leaf.NotBefore.Add(life * 2 / 3)}
}

// drop forgets the certificate of id.
func (c *certCache) drop(id uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.certs, id)
}
