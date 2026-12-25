package gateway

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
)

func TestKindHTTPAlias(t *testing.T) { require.Equal(t, connector.KindHTTP, KindHTTP) }

// A basic credential hides its password and the base64 of user:password;
// a cookie hides each value of at least mask.MinSecretLen bytes.
func TestSecretValuesHTTPKinds(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("alice:pw"))
	for name, tc := range map[string]struct {
		secret Secret
		want   []string
	}{
		"basic":          {Secret{Kind: "basic", Value: []byte(`{"username":"alice","password":"pw"}`)}, []string{"pw", b64}},
		"basic no pass":  {Secret{Kind: "basic", Value: []byte(`{"username":"alice","password":""}`)}, []string{base64.StdEncoding.EncodeToString([]byte("alice:"))}},
		"basic invalid":  {Secret{Kind: "basic", Value: []byte("raw")}, []string{"raw"}},
		"cookie":         {Secret{Kind: "cookie", Value: []byte("sid=abcd1234; csrf=xy; t=\"quoted-val\"")}, []string{"abcd1234", "quoted-val"}},
		"cookie invalid": {Secret{Kind: "cookie", Value: []byte(";;")}, []string{";;"}},
	} {
		var got []string
		for _, v := range tc.secret.Values() {
			got = append(got, string(v))
		}
		require.ElementsMatch(t, tc.want, got, name)
	}
	s := Secret{Kind: "basic", Value: []byte(`{"username":"alice","password":"pw"}`)}
	require.Equal(t, "Basic [redacted] and [redacted]", s.Redact("Basic "+b64+" and pw"))
	vs := s.Values()
	require.Equal(t, b64, string(vs[0]), "the longest value goes first")
}

func TestUsableHTTPKinds(t *testing.T) {
	require.NoError(t, usable("basic", []byte(`{"username":"u","password":"p"}`)))
	require.Error(t, usable("basic", []byte(`u:p`)))
	require.Error(t, usable("basic", []byte(`{"username":"u:x","password":"p"}`)))
	require.NoError(t, usable("cookie", []byte("sid=1; csrf=2")))
	require.Error(t, usable("cookie", []byte("")))
	require.Error(t, usable("cookie", []byte("no pair")))
}
