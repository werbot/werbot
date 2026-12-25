package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/mask"
)

func kubeconfigSecret(user string) Secret {
	return Secret{Kind: "kubeconfig", Value: []byte(`{"current-context":"c","contexts":[{"name":"c","context":{"user":"u"}}],` +
		`"users":[{"name":"u","user":{` + user + `}}]}`)}
}

// clientPair is a client certificate and its key.
func clientPair(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// Ruling C19: the values inside a kubeconfig are hidden, not only the whole file.
func TestSecretValuesOfKubeconfig(t *testing.T) {
	token := uuid.NewString()
	s := kubeconfigSecret(`"token":"` + token + `"`)
	require.NoError(t, usable(s.Kind, s.Value))
	require.True(t, s.Redact("login "+token+" failed") == "login [redacted] failed", "the token stays")

	certPEM, keyPEM := clientPair(t)
	stored := base64.StdEncoding.EncodeToString(keyPEM)
	s = kubeconfigSecret(`"client-certificate-data":"` + base64.StdEncoding.EncodeToString(certPEM) + `","client-key-data":"` + stored + `"`)
	require.NoError(t, usable(s.Kind, s.Value))
	vs := s.Values()
	require.Len(t, vs, 2)
	require.Greater(t, len(vs[0]), len(vs[1]), "the longest comes first")
	require.True(t, s.Redact("a "+stored+" b "+strings.TrimSpace(string(keyPEM))+" c") == "a [redacted] b [redacted] c", "the key stays")

	s = Secret{Kind: "kubeconfig", Value: []byte("{" + token)}
	require.Error(t, usable(s.Kind, s.Value))
	require.True(t, s.Redact("a {"+token+" b") == "a [redacted] b", "an unreadable value stays")
}

// The hook for the querylog reads a kubeconfig once, and again after a refetch.
func TestSentRedactor(t *testing.T) {
	first, second := uuid.NewString(), uuid.NewString()
	s := &Session{Secret: kubeconfigSecret(`"token":"` + first + `"`)}
	redact := s.sentRedactor()
	require.True(t, redact("a "+first+" b "+second) == "a [redacted] b "+second, "the token stays")
	require.Less(t, testing.AllocsPerRun(20, func() { redact("GET /api/v1/pods") }), 10.0, "the kubeconfig is read again")
	s.prior, s.Secret = s.Secret, kubeconfigSecret(`"token":"`+second+`"`)
	require.True(t, redact("a "+first+" b "+second) == "a [redacted] b [redacted]", "a token stays")
	require.Equal(t, "text", (&Session{}).sentRedactor()("text"))

	// A refetch sets the new credential and the one it replaced, not both at once.
	s = &Session{Secret: kubeconfigSecret(`"token":"` + second + `"`)}
	redact = s.sentRedactor()
	require.True(t, redact(first) == first, "nothing to hide yet")
	s.prior = kubeconfigSecret(`"token":"` + first + `"`)
	require.True(t, redact(first+" "+second) == "[redacted] [redacted]", "the replaced token stays")

	// A value shorter than mask.MinSecretLen stays: it would garble ordinary text.
	short := strings.Repeat("p", mask.MinSecretLen-1)
	require.Equal(t, short, (&Session{Secret: Secret{Kind: "password", Value: []byte(short)}}).sentRedactor()(short))
	require.Equal(t, "[redacted]", (&Session{Secret: Secret{Kind: "password", Value: []byte(short + "p")}}).sentRedactor()(short+"p"))
}
