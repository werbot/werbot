package mongoconnector

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// testCA issues certificates for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "werbot test CA"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// issue is a certificate and key in one PEM value for cn: a server
// certificate for hosts (IP addresses or names), a client one without.
func (ca *testCA) issue(t *testing.T, cn string, hosts ...string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	for _, h := range hosts {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	k, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: k})...)
}

func TestMongoX509Auth(t *testing.T) {
	ca := newCA(t)
	srv := ca.server(t, "127.0.0.1")
	srv.ClientCAs, srv.ClientAuth = x509.NewCertPool(), tls.RequireAndVerifyClientCert
	srv.ClientCAs.AddCert(ca.cert)
	db := startDB(t, mongotest.Options{TLS: srv})
	cert := gateway.Secret{Kind: string(connector.CredentialClientCert), Value: ca.issue(t, "werbot-agent")}
	verifyFull := func(c *mongodbv1.Config) {
		c.TlsMode, c.CaPem, c.Username, c.AgentUsername = "verify-full", ca.pem, "", ""
	}
	g := listenGW(t, gwOpts{db: db, cfg: verifyFull, secret: &cert, hooks: gateway.SessionHooks{Limits: &gateway.AgentLimits{MaxResultBytes: 1 << 20, MaxQueries: 10}}})
	okReply(t, run(t, g.conn(t), 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "admin"}}))
	require.Equal(t, []string{"x509"}, db.Logins(), "MONGODB-X509 on $external with the client certificate, no agent_username needed")
	require.Equal(t, "x509", db.Msgs()[0].User)

	other := newCA(t) // verify-full: a server outside ca_pem is refused
	g = listenGW(t, gwOpts{db: db, cfg: func(c *mongodbv1.Config) { verifyFull(c); c.CaPem = other.pem }, secret: &cert})
	require.ErrorContains(t, g.failed(t), "certificate signed by unknown authority")
	require.Len(t, db.Logins(), 1)
}

// server is a TLS server configuration with a certificate for hosts.
func (ca *testCA) server(t *testing.T, hosts ...string) *tls.Config {
	t.Helper()
	pem := ca.issue(t, hosts[0], hosts...)
	pair, err := tls.X509KeyPair(pem, pem)
	require.NoError(t, err)
	return &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
}

// The redirect verifies the primary's certificate against the primary's
// host, not the seed's (Ruling G13).
func TestMongoRedirectVerifiesPrimary(t *testing.T) {
	ca := newCA(t)
	for name, primaryHost := range map[string]string{"primary's host": "127.0.0.1", "seed's host": "localhost"} {
		t.Run(name, func(t *testing.T) {
			primary := startDB(t, mongotest.Options{TLS: ca.server(t, primaryHost), Hello: bson.D{{Key: "setName", Value: "rs0"}}})
			seed := startDB(t, mongotest.Options{TLS: ca.server(t, "localhost"), Hello: secondaryOf(primary.Addr, primary.Addr)})
			g := listenGW(t, gwOpts{db: seed, cfg: func(c *mongodbv1.Config) {
				c.Host, c.ReplicaSet, c.TlsMode, c.CaPem = "localhost", "rs0", "verify-full", ca.pem
			}})
			if primaryHost == "localhost" {
				require.ErrorContains(t, g.failed(t), "cannot validate certificate for 127.0.0.1")
				return
			}
			okReply(t, run(t, g.conn(t), 1, bson.D{{Key: "ping", Value: 1}, {Key: "$db", Value: "app"}}))
			require.Equal(t, []string{"ping"}, primary.Commands())
		})
	}
}
