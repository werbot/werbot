package oauth_test

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
)

const testClientID = "https://client.example/cimd.json"

func TestValidateClientIDURL(t *testing.T) {
	u, err := oauth.ValidateClientIDURL(testClientID)
	require.NoError(t, err)
	assert.Equal(t, "client.example", u.Hostname())
	_, err = oauth.ValidateClientIDURL("https://client.example:8443/a/b.json")
	require.NoError(t, err)
	for _, bad := range []string{
		"http://client.example/c", "https://client.example/", "https://client.example", "https://u@client.example/c",
		"https://u:p@client.example/c", "https://client.example/c#f", "https://client.example/c#", "https://client.example/c?a=1",
		"https://client.example/c?", "https://client.example/a/../c", "https://client.example/a/./c", "https://client.example/%2e%2e/c",
		"https://client.example/c/..", "https:client.example/c", "https:///c", "werbot-cli", "", "ftp://client.example/c", " https://client.example/c",
	} {
		_, err := oauth.ValidateClientIDURL(bad)
		assert.Error(t, err, bad)
	}
}

// cimdDoc is a valid document of clientID; set overrides its fields (nil deletes one).
func cimdDoc(clientID string, set map[string]any) []byte {
	doc := map[string]any{
		"client_id": clientID, "client_name": "Claude Code", "client_uri": "https://client.example",
		"redirect_uris":              []string{"http://127.0.0.1/cb", "https://app.example/cb"},
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"},
	}
	for k, v := range set {
		if v == nil {
			delete(doc, k)
			continue
		}
		doc[k] = v
	}
	b, _ := json.Marshal(doc)
	return b
}

func TestParseCIMD(t *testing.T) {
	md, err := oauth.ParseCIMD(testClientID, cimdDoc(testClientID, nil))
	require.NoError(t, err)
	assert.Equal(t, &oauth.ClientMetadata{
		ClientID: testClientID, Kind: oauth.ClientKindCIMD, ClientName: "Claude Code", ClientURI: "https://client.example",
		RedirectURIs: []string{"http://127.0.0.1/cb", "https://app.example/cb"},
	}, md)

	eleven := make([]string, 11)
	for i := range eleven {
		eleven[i] = fmt.Sprintf("https://app.example/cb%d", i)
	}
	bad := map[string][]byte{
		"client_id differs":    cimdDoc("https://client.example/other.json", nil),
		"no client_id":         cimdDoc(testClientID, map[string]any{"client_id": nil}),
		"client_secret":        cimdDoc(testClientID, map[string]any{"client_secret": "s"}),
		"null client_secret":   []byte(strings.Replace(string(cimdDoc(testClientID, nil)), "{", `{"client_secret":null,`, 1)),
		"secret expiry":        cimdDoc(testClientID, map[string]any{"client_secret_expires_at": 0}),
		"auth method basic":    cimdDoc(testClientID, map[string]any{"token_endpoint_auth_method": "client_secret_basic"}),
		"no redirects":         cimdDoc(testClientID, map[string]any{"redirect_uris": []string{}}),
		"redirects missing":    cimdDoc(testClientID, map[string]any{"redirect_uris": nil}),
		"11 redirects":         cimdDoc(testClientID, map[string]any{"redirect_uris": eleven}),
		"http redirect":        cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"http://evil.example/cb"}}),
		"loopback alias":       cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"http://127.0.0.2/cb"}}),
		"custom scheme":        cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"app://cb"}}),
		"redirect fragment":    cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"https://app.example/cb#f"}}),
		"redirect userinfo":    cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"https://u@app.example/cb"}}),
		"https without host":   cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"https:///cb"}}),
		"long name":            cimdDoc(testClientID, map[string]any{"client_name": strings.Repeat("n", 129)}),
		"http client_uri":      cimdDoc(testClientID, map[string]any{"client_uri": "http://client.example"}),
		"not json":             []byte("<html>"),
		"array":                []byte(`[1]`),
		"null":                 []byte(`null`),
		"redirects not string": cimdDoc(testClientID, map[string]any{"redirect_uris": []int{1}}),
	}
	for name, body := range bad {
		_, err := oauth.ParseCIMD(testClientID, body)
		assert.Error(t, err, name)
	}
	_, err = oauth.ParseCIMD("https://client.example/", cimdDoc("https://client.example/", nil))
	assert.Error(t, err, "client_id URL is checked too")

	md, err = oauth.ParseCIMD(testClientID, cimdDoc(testClientID, map[string]any{
		"client_name": nil, "client_uri": nil, "token_endpoint_auth_method": nil,
		"redirect_uris": []string{"http://localhost/cb", "http://[::1]:8080/cb", "https://app.example/cb?x=1"},
	}))
	require.NoError(t, err)
	assert.Equal(t, "client.example", md.ClientName, "empty name: host of client_id")
	assert.Empty(t, md.ClientURI)
	_, err = oauth.ParseCIMD(testClientID, cimdDoc(testClientID, map[string]any{"client_name": strings.Repeat("я", 128)}))
	assert.NoError(t, err, "128 characters")
}

// TestParseCIMDErrorsHideBody: an error never repeats the document.
func TestParseCIMDErrorsHideBody(t *testing.T) {
	for _, body := range [][]byte{
		cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"http://secret-marker.example/cb"}}),
		cimdDoc("https://secret-marker.example/c", nil),
		[]byte(`{"client_id": secret-marker}`),
	} {
		_, err := oauth.ParseCIMD(testClientID, body)
		require.Error(t, err)
		if strings.Contains(err.Error(), "secret-marker") {
			t.Fatal("parse error repeats the document")
		}
	}
}

func FuzzCIMD(f *testing.F) {
	f.Add(testClientID, cimdDoc(testClientID, nil))
	f.Add(testClientID, cimdDoc(testClientID, map[string]any{"redirect_uris": []string{"http://localhost:1/cb"}}))
	f.Add(testClientID, cimdDoc(testClientID, map[string]any{"client_secret": "x"}))
	f.Add("https://a.example/x/y", []byte(`{"client_id":"https://a.example/x/y","redirect_uris":["https://a.example/cb"]}`))
	f.Add(testClientID, []byte(`{"client_id":"https://client.example/cimd.json","CLIENT_ID":"x","redirect_uris":["http://[::1]/cb"]}`))
	f.Fuzz(func(t *testing.T, clientID string, body []byte) {
		if md, err := oauth.ParseCIMD(clientID, body); err == nil {
			checkParsed(t, clientID, md)
		}
	})
}

// checkParsed asserts what ParseCIMD guarantees of an accepted document.
func checkParsed(t *testing.T, clientID string, md *oauth.ClientMetadata) {
	t.Helper()
	if md.ClientID != clientID || md.Kind != oauth.ClientKindCIMD {
		t.Fatalf("client_id %q parsed as %q", clientID, md.ClientID)
	}
	if _, err := oauth.ValidateClientIDURL(clientID); err != nil {
		t.Fatalf("accepted client_id %q: %v", clientID, err)
	}
	if n := len(md.RedirectURIs); n < 1 || n > 10 {
		t.Fatalf("%d redirect_uris", n)
	}
	for _, r := range md.RedirectURIs {
		if !httpsOrLoopback(r) {
			t.Fatalf("redirect %q is neither https nor loopback http", r)
		}
	}
	if md.ClientName == "" || len([]rune(md.ClientName)) > 128 {
		t.Fatalf("client_name %q", md.ClientName)
	}
}

// httpsOrLoopback: https with a host or http on a loopback name, without
// userinfo or a fragment.
func httpsOrLoopback(r string) bool {
	u, err := url.Parse(r)
	if err != nil || u.User != nil || u.Fragment != "" {
		return false
	}
	h := u.Hostname()
	return (u.Scheme == "https" && h != "") || (u.Scheme == "http" && (h == "127.0.0.1" || h == "::1" || h == "localhost"))
}
