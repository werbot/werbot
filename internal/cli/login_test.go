package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/platform/sshca"
)

func TestLoginRequiresServer(t *testing.T) {
	h := newHarness(t)
	h.logout(t)
	assert.EqualError(t, h.run("login"), "--server is required")
}

// --server wins over WERBOT_SERVER, which wins over the last login.
func TestLoginServerSources(t *testing.T) {
	h := newHarness(t)
	_ = h.run("login") // the opener cancels the flow once it has the URL
	assert.Contains(t, h.opened, h.srv.URL+"/oauth/authorize?", "current")

	h.vars["WERBOT_SERVER"] = "http://env.example"
	_ = h.run("login")
	assert.Contains(t, h.opened, "http://env.example/oauth/authorize?", "env")

	_ = h.run("login", "--server", "http://flag.example")
	assert.Contains(t, h.opened, "http://flag.example/oauth/authorize?", "flag")
}

func TestStatus(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.run("status"))
	for _, want := range []string{"Server: " + h.srv.URL, "User: alice", "Organization: Acme", "Token expires: ", "Certificate: valid until "} {
		assert.Contains(t, h.out.String(), want)
	}
}

// status renews a certificate with less than 10 minutes left.
func TestStatusRenewsCertificate(t *testing.T) {
	h := newHarness(t)
	h.plantCert(t, 5*time.Minute)
	require.NoError(t, h.run("status"))
	assert.Equal(t, 1, h.issued)
	until := time.Now().Add(sshca.UserCertTTL).UTC().Truncate(time.Second)
	assert.Regexp(t, `Certificate: valid until `+until.Format("2006-01-02T15"), h.out.String())
}

// Without a certificate and with renewal refused, status still prints and returns the error.
func TestStatusNoCertificate(t *testing.T) {
	h := newHarness(t)
	h.certFail = true
	require.NoError(t, removeCert(h))
	assert.EqualError(t, h.run("status"), "issue a certificate: unavailable")
	assert.Contains(t, h.out.String(), "Certificate: none")
}

func TestStatusNotLoggedIn(t *testing.T) {
	h := newHarness(t)
	h.logout(t)
	assert.EqualError(t, h.run("status"), "not logged in; run werbot login --server <url>")
}

func TestStatusJSON(t *testing.T) {
	h := newHarness(t)
	p, err := clientauth.Current(h.home, h.env.Getenv)
	require.NoError(t, err)
	p.AccessExpiry = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, p.Save(h.home))
	cert := h.plantCert(t, sshca.UserCertTTL)
	require.NoError(t, h.run("status", "--json"))
	want := map[string]string{ //nolint:gosec // test data, not credentials
		"server": h.srv.URL, "login": "alice", "organization": "Acme", "state": "ok",
		"token_expires":       "2030-01-02T03:04:05Z",
		"certificate_expires": time.Unix(int64(cert.ValidBefore), 0).UTC().Format(time.RFC3339), //nolint:gosec // test time
	}
	raw, err := json.Marshal(want)
	require.NoError(t, err)
	assert.JSONEq(t, string(raw), h.out.String())
}

// addProfile saves a profile of server for alice next to the harness profile.
func addProfile(t *testing.T, h *harness, server string) {
	t.Helper()
	p := &clientauth.Profile{
		Server: server, Login: "alice", AccessToken: "a", RefreshToken: "r",
		AccessExpiry: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	require.NoError(t, p.Save(h.home))
}

func TestStatusAllJSON(t *testing.T) {
	h := newHarness(t)
	expired := newHarness(t)
	expired.unauth = true
	addProfile(t, h, expired.srv.URL)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	addProfile(t, h, down.URL)

	require.NoError(t, h.run("status", "--all", "--json"))
	var got struct {
		Profiles []map[string]string `json:"profiles"`
	}
	require.NoError(t, json.Unmarshal(h.out.Bytes(), &got))
	byServer := map[string]map[string]string{}
	for _, p := range got.Profiles {
		byServer[p["server"]] = p
	}
	require.Len(t, byServer, 3)
	assert.Equal(t, "ok", byServer[h.srv.URL]["state"])
	assert.Equal(t, "Acme", byServer[h.srv.URL]["organization"])
	assert.Equal(t, "expired", byServer[expired.srv.URL]["state"])
	assert.NotContains(t, byServer[expired.srv.URL], "organization")
	assert.Equal(t, "2030-01-02T03:04:05Z", byServer[expired.srv.URL]["token_expires"])
	assert.Equal(t, "error", byServer[down.URL]["state"])
	assert.NotEmpty(t, byServer[down.URL]["error"])
	assert.Zero(t, h.issued, "--all does not renew certificates")
}

func TestStatusAllTable(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.run("status", "--all"))
	lines := strings.Split(strings.TrimSpace(h.out.String()), "\n")
	require.Len(t, lines, 2)
	assert.Regexp(t, `^SERVER\s+LOGIN\s+TOKEN EXPIRES\s+CERTIFICATE\s+STATE$`, lines[0])
	assert.Regexp(t, `^http://\S+\s+alice\s+\S+Z\s+\S+Z\s+ok$`, lines[1])
}

// A hanging server ends in state "error" after the timeout; the next profile is still checked.
func TestStatusAllTimeout(t *testing.T) {
	old := statusAllTimeout
	statusAllTimeout = 100 * time.Millisecond
	t.Cleanup(func() { statusAllTimeout = old })
	h := newHarness(t)
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(hang.Close)
	addProfile(t, h, hang.URL)

	start := time.Now()
	require.NoError(t, h.run("status", "--all", "--json"))
	assert.Less(t, time.Since(start), 2*time.Second)
	var got struct {
		Profiles []map[string]string `json:"profiles"`
	}
	require.NoError(t, json.Unmarshal(h.out.Bytes(), &got))
	states := map[string]string{}
	for _, p := range got.Profiles {
		states[p["server"]] = p["state"]
	}
	assert.Equal(t, "error", states[hang.URL])
	assert.Equal(t, "ok", states[h.srv.URL])
}

func TestLoginPromptsServer(t *testing.T) {
	h := newHarness(t)
	h.logout(t)
	h.env.Interactive = true
	h.env.Stdin = strings.NewReader("http://typed.example\n")
	_ = h.run("login")
	assert.Contains(t, h.errOut.String(), "Server URL: ")
	assert.Contains(t, h.opened, "http://typed.example/oauth/authorize?")
}

func TestLoginPromptKeepsLast(t *testing.T) {
	h := newHarness(t)
	h.env.Interactive = true
	h.env.Stdin = strings.NewReader("\n")
	_ = h.run("login")
	assert.Contains(t, h.errOut.String(), "Server URL ["+h.srv.URL+"]: ")
	assert.Contains(t, h.opened, h.srv.URL+"/oauth/authorize?")
}

func TestLoginNoPromptWhenNotInteractive(t *testing.T) {
	h := newHarness(t)
	h.logout(t)
	assert.EqualError(t, h.run("login"), "--server is required")
	assert.NotContains(t, h.errOut.String(), "Server URL")
}

func TestLoginPromptEmptyFails(t *testing.T) {
	h := newHarness(t)
	h.logout(t)
	h.env.Interactive = true
	assert.EqualError(t, h.run("login"), "--server is required")
}

func TestLoginPromptEOFDoesNotLogin(t *testing.T) {
	h := newHarness(t)
	h.env.Interactive = true
	h.env.Stdin = strings.NewReader("")
	assert.EqualError(t, h.run("login"), "--server is required")
	assert.Empty(t, h.opened)
}

func TestStatusAllTableShowsError(t *testing.T) {
	h := newHarness(t)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	addProfile(t, h, down.URL)
	require.NoError(t, h.run("status", "--all"))
	assert.Regexp(t, `(?m)^`+regexp.QuoteMeta(down.URL)+`\s.*\serror: \S`, h.out.String())
}
