package kubernetes

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"math/big"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testToken = "test-token-marker-abc_123"

// testPair is a self-signed client certificate and its key, both PEM.
func testPair(t *testing.T) (cert, key []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gateway.example.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	raw, err := x509.MarshalECPrivateKey(k)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw})
}

// kubeconfig is a config with one context whose user has the lines of user.
func kubeconfig(user ...string) []byte {
	return []byte(`apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: c
  cluster: {server: "https://ignored.example.test", certificate-authority: /ignored}
contexts:
- name: ctx
  context: {cluster: c, user: u}
users:
- name: u
  user:
    ` + strings.Join(user, "\n    ") + "\n")
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// parsed asserts that in gives want. Nothing is printed: a failure message
// must not show a credential.
func parsed(t *testing.T, in []byte, want Auth, name string) {
	t.Helper()
	got, err := ParseKubeconfig(in)
	assert.True(t, err == nil, "%s: refused", name)
	assert.True(t, reflect.DeepEqual(want, got), "%s: another credential", name)
}

// refusedAs asserts that in is refused with the text want and gives no
// credential, and prints neither on failure.
func refusedAs(t *testing.T, in []byte, want, name string) {
	t.Helper()
	got, err := ParseKubeconfig(in)
	assert.True(t, err != nil && err.Error() == want, "%s: not refused with %q", name, want)
	assert.True(t, reflect.DeepEqual(Auth{}, got), "%s: a credential with a refusal", name)
}

func TestParseKubeconfig(t *testing.T) {
	cert, key := testPair(t)
	pair := []string{"client-certificate-data: " + b64(cert), "client-key-data: " + b64(key)}

	parsed(t, kubeconfig("token: "+testToken), Auth{Token: testToken}, "token")
	parsed(t, kubeconfig(pair...), Auth{CertPEM: cert, KeyPEM: key}, "certificate")
	// The only context needs no current-context.
	parsed(t, []byte(`{"contexts":[{"name":"a","context":{"user":"u"}}],"users":[{"name":"u","user":{"token":"`+testToken+`"}}]}`),
		Auth{Token: testToken}, "one context")
	// current-context picks its user among several.
	parsed(t, []byte(`{"current-context":"b","contexts":[{"name":"a","context":{"user":"x"}},{"name":"b","context":{"user":"y"}}],
		"users":[{"name":"x","user":{"token":"x-token"}},{"name":"y","user":{"token":"y-token"}}]}`), Auth{Token: "y-token"}, "current context")

	two := `{"contexts":[{"name":"a","context":{"user":"u"}},{"name":"b","context":{"user":"u"}}],"users":[{"name":"u","user":{"token":"` + testToken + `"}}]}`
	for name, tc := range map[string]struct {
		in   []byte
		want string
	}{
		"exec":                {kubeconfig("token: "+testToken, "exec: {command: aws}"), "kubeconfig exec plugins are not allowed"},
		"auth provider":       {kubeconfig("auth-provider: {name: oidc}"), "kubeconfig auth providers are not allowed"},
		"token file":          {kubeconfig("tokenFile: /var/run/token"), "kubeconfig must embed credentials"},
		"certificate file":    {kubeconfig("client-certificate: /c.pem", pair[1]), "kubeconfig must embed credentials"},
		"key file":            {kubeconfig(pair[0], "client-key: /k.pem"), "kubeconfig must embed credentials"},
		"user name":           {kubeconfig("username: admin"), "kubeconfig basic auth is not supported"},
		"password":            {kubeconfig("token: "+testToken, "password: p"), "kubeconfig basic auth is not supported"},
		"as":                  {kubeconfig("token: "+testToken, "as: somebody"), "kubeconfig impersonation is not supported"},
		"as uid":              {kubeconfig("token: "+testToken, "as-uid: 'u-1'"), "kubeconfig impersonation is not supported"},
		"as groups":           {kubeconfig("token: "+testToken, "as-groups: [viewers]"), "kubeconfig impersonation is not supported"},
		"as user extra":       {kubeconfig("token: "+testToken, "as-user-extra: {scopes: [read]}"), "kubeconfig impersonation is not supported"},
		"no credential":       {kubeconfig("extensions: []"), "kubeconfig has no token or client certificate"},
		"both":                {kubeconfig(append([]string{"token: " + testToken}, pair...)...), "kubeconfig must hold a token or a client certificate, not both"},
		"certificate alone":   {kubeconfig(pair[0]), "kubeconfig client certificate and key are not a valid pair"},
		"key alone":           {kubeconfig(pair[1]), "kubeconfig client certificate and key are not a valid pair"},
		"not a pair":          {kubeconfig("client-certificate-data: eA==", "client-key-data: eA=="), "kubeconfig client certificate and key are not a valid pair"},
		"token with a space":  {kubeconfig(`token: "a b"`), "kubeconfig token must be printable characters without spaces"},
		"token with newline":  {kubeconfig(`token: "a\nb"`), "kubeconfig token must be printable characters without spaces"},
		"certificate base64":  {kubeconfig("client-certificate-data: '!!'", pair[1]), "kubeconfig is not valid"},
		"key base64":          {kubeconfig(pair[0], "client-key-data: '!!'"), "kubeconfig is not valid"},
		"two contexts":        {[]byte(two), "kubeconfig has no current context"},
		"unknown current":     {[]byte(strings.Replace(two, "{", `{"current-context":"z",`, 1)), "kubeconfig has no current context"},
		"empty":               {nil, "kubeconfig has no current context"},
		"context of no user":  {[]byte(`{"contexts":[{"name":"a","context":{"user":"gone"}}]}`), "kubeconfig has no token or client certificate"},
		"over the size limit": {append(kubeconfig("token: "+testToken), []byte("#"+strings.Repeat("a", MaxKubeconfig))...), "kubeconfig is too large"},
	} {
		refusedAs(t, tc.in, tc.want, name)
	}

	whole := kubeconfig("token: " + testToken)
	whole = append(whole, '#')
	whole = append(whole, strings.Repeat("a", MaxKubeconfig-len(whole))...)
	parsed(t, whole, Auth{Token: testToken}, "exactly the limit")
}

// A kubeconfig as kubectl writes it, in both forms, is accepted: with cluster
// data, namespaces, preferences and extensions the gateway does not read.
func TestParseKubeconfigAsKubectlWrites(t *testing.T) {
	cert, key := testPair(t)
	want := Auth{CertPEM: cert, KeyPEM: key}
	parsed(t, []byte(`apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: `+b64(cert)+`
    extensions:
    - extension:
        last-update: Tue, 22 Dec 2026 10:00:00 UTC
        provider: minikube.sigs.k8s.io
        version: v1.37.0
      name: cluster_info
    server: https://127.0.0.1:6443
  name: local
contexts:
- context:
    cluster: local
    namespace: default
    user: local
  name: local
current-context: local
kind: Config
preferences: {}
users:
- name: local
  user:
    client-certificate-data: `+b64(cert)+`
    client-key-data: `+b64(key)+`
`), want, "yaml")
	parsed(t, []byte(`{
    "kind": "Config",
    "apiVersion": "v1",
    "preferences": {},
    "clusters": [
        {"name": "local", "cluster": {"server": "https://127.0.0.1:6443", "certificate-authority-data": "`+b64(cert)+`"}}
    ],
    "users": [
        {"name": "local", "user": {"client-certificate-data": "`+b64(cert)+`", "client-key-data": "`+b64(key)+`"}}
    ],
    "contexts": [
        {"name": "local", "context": {"cluster": "local", "user": "local"}}
    ],
    "current-context": "local"
}
`), want, "json")
	parsed(t, append([]byte("---\n"), kubeconfig("token: "+testToken)...), Auth{Token: testToken}, "a document marker")
}

// What a kubeconfig never needs, and what would let two readers see two
// files, is refused: each case differs from an accepted file in one point.
func TestParseKubeconfigAmbiguous(t *testing.T) {
	plain := string(kubeconfig("token: " + testToken))
	parsed(t, []byte(plain), Auth{Token: testToken}, "positive control")
	for name, in := range map[string]string{
		"anchor":              string(kubeconfig("token: &a " + testToken)),
		"alias":               "x: &a b\ny: *a\n" + plain,
		"merge key":           string(kubeconfig("token: "+testToken, "<<: {exec: {command: x}}")),
		"second document":     plain + "---\n" + plain,
		"empty second":        plain + "---\n",
		"broken second":       plain + "---\n\t: [",
		"key twice":           string(kubeconfig("token: "+testToken, "token: other")),
		"top key twice":       plain + "current-context: ctx\n",
		"key in another case": string(kubeconfig("token: "+testToken, "Token: other")),
		"refused key twin":    string(kubeconfig("token: "+testToken, "tokenFile: ''", "tokenfile: /t")),
		"encoded key":         string(kubeconfig("!!binary dG9rZW4=: " + testToken)),
		"key that is no name": string(kubeconfig("token: "+testToken, "? [a]\n    : b")),
	} {
		refusedAs(t, []byte(in), "kubeconfig is not valid", name)
	}

	const twoNames = "kubeconfig has two users or two contexts of one name"
	doc := func(contexts, users string) []byte {
		return []byte(`{"current-context":"a","contexts":[` + contexts + `],"users":[` + users + `]}`)
	}
	ctxA := `{"name":"a","context":{"user":"u"}}`
	userU := `{"name":"u","user":{"token":"` + testToken + `"}}`
	parsed(t, doc(ctxA, userU), Auth{Token: testToken}, "positive control")
	refusedAs(t, doc(ctxA, userU+","+userU), twoNames, "two users")
	refusedAs(t, doc(ctxA+","+ctxA, userU), twoNames, "two contexts")
}

// A mapping has at most 256 keys, also one the gateway does not read.
func TestParseKubeconfigMappingKeys(t *testing.T) {
	withKeys := func(n int) []byte {
		b := append(kubeconfig("token: "+testToken), "preferences:\n"...)
		for i := range n {
			b = fmt.Appendf(b, "  k%d: v\n", i)
		}
		return b
	}
	parsed(t, withKeys(256), Auth{Token: testToken}, "256 keys")
	refusedAs(t, withKeys(257), "kubeconfig is not valid", "257 keys")
}

// refusedCheaply asserts that in, a file within the size limit, is not valid
// and that refusing it made nothing of what it expands to.
func refusedCheaply(t *testing.T, in []byte, name string) {
	t.Helper()
	require.LessOrEqual(t, len(in), MaxKubeconfig, name)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := ParseKubeconfig(in)
	runtime.ReadMemStats(&after)
	assert.True(t, err != nil && err.Error() == "kubeconfig is not valid", "%s: not refused", name)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(8<<20), name)
}

// utf16LE is s in UTF-16 with its byte order mark, which the library reads too.
func utf16LE(s string) []byte {
	out := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(s)) {
		out = binary.LittleEndian.AppendUint16(out, u)
	}
	return out
}

// The size limit holds for what the parser makes of a file too: aliases, which
// could repeat a value many times, are never followed, and a tag directive,
// whose prefix the parser copies into every tag, never reaches it.
func TestParseKubeconfigExpandsNothing(t *testing.T) {
	// Expanded, the file is 12 MB, and a conversion copies it several times.
	refusedCheaply(t, []byte("a: &a "+strings.Repeat("x", 7000)+"\nb: ["+strings.Repeat("*a,", 1700)+"]\n"), "aliases")
	// Each of the 2000 tags would hold the 12000 bytes of the prefix: 24 MB.
	tagged := "%TAG !a! !" + strings.Repeat("x", 12000) + "\n---\n" + string(kubeconfig("token: "+testToken)) +
		"preferences: [" + strings.Repeat("!a!b c,", 2000) + "]\n"
	refusedCheaply(t, []byte(tagged), "tag directive")
	refusedCheaply(t, utf16LE(tagged), "tag directive in UTF-16")

	// A byte order mark of UTF-8 changes nothing: such a file is accepted.
	parsed(t, append([]byte("\xef\xbb\xbf"), kubeconfig("token: "+testToken)...), Auth{Token: testToken}, "UTF-8 with a mark")
}

// A refused kubeconfig never shows a value of it, not even a part: parser
// errors quote their input.
func TestSecretValuesOfKubeconfig(t *testing.T) {
	cert, key := testPair(t)
	secrets := []string{testToken, b64(cert), b64(key), string(key), strings.Split(string(key), "\n")[1]}
	parsed(t, kubeconfig("token: "+testToken), Auth{Token: testToken}, "positive control")

	for name, in := range map[string][]byte{
		"unknown alias":  kubeconfig("token: *" + testToken),
		"wrong type":     kubeconfig("token: [" + testToken + "]"),
		"broken yaml":    kubeconfig("token: "+testToken, "\tx"),
		"broken key":     kubeconfig("client-certificate-data: "+b64(cert), "client-key-data: "+b64(key)+"!"),
		"refused field":  kubeconfig("token: "+testToken, "exec: {command: x}"),
		"both":           kubeconfig("token: "+testToken, "client-certificate-data: "+b64(cert), "client-key-data: "+b64(key)),
		"key as a token": kubeconfig("token: |", "  "+strings.ReplaceAll(string(key), "\n", "\n      ")),
		"twice":          kubeconfig("token: "+testToken, "token: "+testToken),
	} {
		_, err := ParseKubeconfig(in)
		require.Error(t, err, name)
		for i, s := range secrets {
			assert.False(t, strings.Contains(err.Error(), s), "%s: value %d in the error", name, i)
		}
	}
}
