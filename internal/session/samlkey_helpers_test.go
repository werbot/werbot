package session

import (
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/samlidp"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

const idpPublicURL = "https://werbot.example.test"

// samlBox is a box with the key made of b.
func samlBox(t *testing.T, b byte) *secretbox.Box {
	t.Helper()
	box, err := secretbox.New(bytes.Repeat([]byte{b}, 32), nil)
	require.NoError(t, err)
	return box
}

// samlKeys are the organization keys of a server on the database of svc with
// the installation keys of box, none cached.
func samlKeys(t *testing.T, svc *Service, box *secretbox.Box) *orgkey.Keys {
	t.Helper()
	keys, err := orgkey.New(t.Context(), svc.pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	return keys
}

// samlProvider is the identity provider of svc with the installation key of samlBox(1).
func samlProvider(t *testing.T, svc *Service) *IdP {
	t.Helper()
	return NewIdP(svc, IdPConfig{PublicURL: idpPublicURL, WebURL: "https://ui.example.test", Keys: samlKeys(t, svc, samlBox(t, 1))})
}

// agentOf is an agent run of p with p's role.
func agentOf(p principal.Principal) principal.Principal {
	p.AgentID, p.RunID = new(uuid.New()), new(uuid.New())
	return p
}

// samlRow is the stored key of org as text; "" without one.
func (e appEnv) samlRow(t *testing.T, org uuid.UUID) (row string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"SELECT coalesce((SELECT k::text FROM saml_idp_key k WHERE org_id = $1), '')", org).Scan(&row))
	return row
}

func parseCert(t *testing.T, certPEM string) *x509.Certificate {
	t.Helper()
	block, rest := pem.Decode([]byte(certPEM))
	require.NotNil(t, block)
	require.Empty(t, rest, "one certificate")
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

// verifies reports whether a service provider that trusts certPEM accepts an
// assertion that k signs.
func verifies(t *testing.T, k samlidp.Key, certPEM string) bool {
	t.Helper()
	now := time.Now()
	doc, err := samlidp.Response(k, samlidp.Assertion{Issuer: idpPublicURL, Audience: "https://sp.example.test", ACSURL: "https://sp.example.test/acs",
		NameID: "someone", NameIDFormat: console.NameIDFormats[0], AuthnAt: now, Now: now})
	require.NoError(t, err)
	_, err = samltest.Check(doc, parseCert(t, certPEM))
	return err == nil
}

// privateDER is the private key of k as it is before sealing.
func privateDER(t *testing.T, k samlidp.Key) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(k.Signer)
	require.NoError(t, err)
	return string(der)
}

// showsKey reports whether text carries the private key of k in a usual form.
func showsKey(t *testing.T, k samlidp.Key, text string) bool {
	t.Helper()
	key, ok := k.Signer.(*rsa.PrivateKey)
	require.True(t, ok)
	der, prime := privateDER(t, k), key.Primes[0].Bytes()
	for _, form := range []string{"PRIVATE KEY", der, string(prime), hex.EncodeToString(prime),
		base64.StdEncoding.EncodeToString([]byte(der))[600:640], key.D.String(), key.Primes[0].String()} {
		if strings.Contains(text, form) {
			return true
		}
	}
	return false
}

// errorChain is the text of err and of every error it wraps: the client sees
// the first, the server logs the rest.
func errorChain(err error) (text string) {
	for ; err != nil; err = errors.Unwrap(err) {
		text += fmt.Sprintf("%+v\n", err)
	}
	return text
}
