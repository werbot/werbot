package gateway

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A header carries no white space at the ends of a value, so a credential that
// goes into one is hidden without it too, the longer form first. A database
// password is sent as it is.
func TestSecretValuesTrimmed(t *testing.T) {
	for name, tc := range map[string]struct {
		secret Secret
		want   []string
	}{
		"headers":              {Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":" k-value\t"}`)}, []string{" k-value\t", "k-value"}},
		"headers, line break":  {Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":"k-value\r\n"}`)}, []string{"k-value\r\n", "k-value"}},
		"headers, only spaces": {Secret{Kind: "headers", Value: []byte(`{"X-Api-Key":" "}`)}, []string{" "}},
		"api_key":              {Secret{Kind: "api_key", Value: []byte("tok ")}, []string{"tok ", "tok"}},
		"api_key, line break":  {Secret{Kind: "api_key", Value: []byte("tok\n")}, []string{"tok\n", "tok"}},
		"bearer":               {Secret{Kind: "bearer", Value: []byte("tok\n")}, []string{"tok\n", "tok"}},
		"assertion":            {Secret{Kind: "assertion", Value: []byte("tok ")}, []string{"tok ", "tok"}},
		"basic":                {Secret{Kind: "basic", Value: []byte(`{"username":"alice","password":"pw "}`)}, []string{"YWxpY2U6cHcg", "pw ", "pw"}},
		"cookie":               {Secret{Kind: "cookie", Value: []byte(`sid="abcd1234 "`)}, []string{"abcd1234 ", "abcd1234"}},
		"cookie, line break":   {Secret{Kind: "cookie", Value: []byte("sid=abcd1234\n")}, []string{"abcd1234"}},
		"cookie, short":        {Secret{Kind: "cookie", Value: []byte(`sid="abc "`)}, []string{"abc "}},
		"password":             {Secret{Kind: "password", Value: []byte("pw ")}, []string{"pw "}},
	} {
		var got []string
		for _, v := range tc.secret.Values() {
			got = append(got, string(v))
		}
		require.Equal(t, tc.want, got, name)
	}
}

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
