package gateway

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Ruling G4: a headers credential is masked and redacted per header value.
func TestSecretValues(t *testing.T) {
	for name, tc := range map[string]struct {
		secret Secret
		want   []string
	}{
		"headers":         {Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"k-value","X-Team":"t-value"}`)}, []string{"k-value", "t-value"}},
		"bearer":          {Secret{Kind: "bearer", Value: []byte("tok")}, []string{"tok"}},
		"password":        {Secret{Kind: "password", Value: []byte("pw")}, []string{"pw"}},
		"invalid headers": {Secret{Kind: "headers", Value: []byte("raw")}, []string{"raw"}},
		"none":            {Secret{}, nil},
	} {
		var got []string
		for _, v := range tc.secret.Values() {
			got = append(got, string(v))
		}
		require.ElementsMatch(t, tc.want, got, name)
	}
	s := Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"k-value","X-Team":"t-value"}`)}
	require.Equal(t, "a [redacted] b [redacted]", s.Redact("a k-value b t-value"))
	s = Secret{Kind: "headers", Value: []byte(`{"A":"abcd","B":"abcdef","V":"2"}`)}
	for range 20 { // map order varies: the longest value goes first every time
		require.Equal(t, "[redacted] [redacted] v2", s.Redact("abcdef abcd v2"), "a header value shorter than mask.MinSecretLen stays")
	}
	require.Equal(t, "login [redacted] failed", Secret{Kind: "password", Value: []byte("pw")}.Redact("login pw failed"),
		"a short password is redacted")
}
