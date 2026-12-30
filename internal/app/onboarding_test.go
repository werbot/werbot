package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/deploy"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/webui"
	"github.com/werbot/werbot/sdk"
)

// Tokens of the right shape that no server issued.
var (
	testJoinToken = "wjt_" + strings.Repeat("Ab0-_", 8) + "xyz." + strings.Repeat("0f", 32)
	testHostToken = "wht_" + strings.Repeat("Cd1-_", 8) + "xyz"
)

const testPackageKey = "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nmQINBGk=\n=abcd\n-----END PGP PUBLIC KEY BLOCK-----\n"

func servedScript(t *testing.T, webURL, version string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	installScriptHandler(webURL, version, testPackageKey).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	return rec.Body.String()
}

// runScript feeds script to sh as `curl | sh -s -- args` does and returns the
// exit code and the output. It refuses to run as root: every case of these
// tests ends at or before the root check, so nothing on the machine changes.
func runScript(t *testing.T, script string, args ...string) (int, string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("install.sh would change this machine as root")
	}
	cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-s", "--"}, args...)...) //nolint:gosec // the script of this repository
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

// scriptFunctions is install.sh without its last line, the only one that starts the work.
func scriptFunctions(t *testing.T) string {
	t.Helper()
	functions, ok := strings.CutSuffix(deploy.InstallScript, "\nmain \"$@\" </dev/null\n")
	require.True(t, ok)
	return functions
}

func TestInstallScriptHandler(t *testing.T) {
	repo, err := os.ReadFile("../../deploy/install.sh")
	require.NoError(t, err)
	require.Equal(t, string(repo), deploy.InstallScript, "embedded as it is in the repository")

	for name, tc := range map[string]struct{ url, version, urlLine string }{
		"release": {"https://ui.example.com", "1.5.0", `WERBOT_URL='https://ui.example.com'`},
		"minor":   {"https://ui.example.com", "1.5", `WERBOT_URL='https://ui.example.com'`},
		"newest":  {"https://ui.example.com", "", `WERBOT_URL='https://ui.example.com'`},
		"quote":   {"https://ui.example.com/it's", "1.5.0", `WERBOT_URL='https://ui.example.com/it'\''s'`},
	} {
		t.Run(name, func(t *testing.T) {
			got := servedScript(t, tc.url, tc.version)
			before, after, ok := strings.Cut(deploy.InstallScript, "\nWERBOT_URL='@WERBOT_URL@'\nWERBOT_VERSION='@WERBOT_VERSION@'\nWERBOT_KEY='@WERBOT_KEY@'\n")
			require.True(t, ok)
			assert.Equal(t, before+"\n"+tc.urlLine+"\nWERBOT_VERSION='"+tc.version+"'\nWERBOT_KEY='"+strings.TrimSpace(testPackageKey)+"'\n"+after, got)
			cmd := exec.CommandContext(t.Context(), "sh", "-n")
			cmd.Stdin = strings.NewReader(got)
			out, err := cmd.CombinedOutput()
			assert.NoError(t, err, "%s", out)
		})
	}

	// The quoted value reaches the shell unchanged.
	code, out := runScript(t, servedScript(t, "https://ui.example.com/it's", "1.5.0"), "--token", testJoinToken)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "https://ui.example.com/it's")
}

func TestInstallVersion(t *testing.T) {
	for server, want := range map[string][2]string{ // Community, Enterprise
		"1.5.2": {"1.5.2", "1.5"}, "dev": {"", ""}, "1.5.0-rc.1": {"", ""}, "1.2.1-next": {"", ""},
	} {
		assert.Equal(t, want, [2]string{installVersion(server, false), installVersion(server, true)}, server)
	}
}

// GET /install.sh needs no session, on the server and through werbot web;
// no other method reaches the UI behind it.
func TestInstallScriptRoute(t *testing.T) {
	pool, _ := dbtest.New(t)
	ui := fstest.MapFS{"index.html": {Data: []byte("<html>app</html>")}}
	cfg := config.Config{HTTPAddr: freeAddr(t), WebURL: "https://ui.example.test", WebEmbedded: true}
	startServe(t, cfg, pool, nil, ui, slog.New(slog.DiscardHandler))
	api := "http://" + cfg.HTTPAddr
	h, err := webui.Handler(webui.Config{APIURL: api}, ui, &atomic.Bool{}, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	web := httptest.NewServer(h)
	defer web.Close()

	for name, base := range map[string]string{"server": api, "werbot web": web.URL} {
		for method, status := range map[string]int{http.MethodGet: http.StatusOK, http.MethodHead: http.StatusOK,
			http.MethodPost: http.StatusMethodNotAllowed, http.MethodDelete: http.StatusMethodNotAllowed} {
			req, err := http.NewRequest(method, base+"/install.sh", nil)
			require.NoError(t, err)
			res, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_ = res.Body.Close()
			assert.Equal(t, status, res.StatusCode, "%s %s", name, method)
			if status != http.StatusOK {
				assert.Equal(t, "GET, HEAD", res.Header.Get("Allow"), "%s %s", name, method)
				continue
			}
			assert.Equal(t, "text/x-shellscript; charset=utf-8", res.Header.Get("Content-Type"), "%s %s", name, method)
			assert.Equal(t, "no-cache", res.Header.Get("Cache-Control"), "%s %s", name, method)
		}
		_, body := get(t, base+"/install.sh")
		assert.Contains(t, body, "\nWERBOT_URL='https://ui.example.test'\nWERBOT_VERSION=''\nWERBOT_KEY='"+strings.TrimSpace(deploy.PackageKey)+"'\n", name)
		assert.NotRegexp(t, `w[jh]t_[A-Za-z0-9_-]{43}`, body, name)
	}
}

// The packages are Community ones: an Enterprise server asks for the newest of its minor.
func TestInstallScriptRouteVersion(t *testing.T) {
	serverVersion(t, "1.5.2")
	for want, modules := range map[string][]sdk.Module{"1.5.2": nil, "1.5": {{Name: "enterprise", Init: func(context.Context, sdk.Host) error { return nil }}}} {
		pool, _ := dbtest.New(t)
		cfg := config.Config{HTTPAddr: freeAddr(t)}
		stop := startServe(t, cfg, pool, modules, fstest.MapFS{}, slog.New(slog.DiscardHandler))
		_, body := get(t, "http://"+cfg.HTTPAddr+"/install.sh")
		assert.Contains(t, body, "\nWERBOT_VERSION='"+want+"'\n")
		stop()
	}
}

func TestInstallScriptArgs(t *testing.T) {
	script := servedScript(t, "https://ui.example.test", "1.5.0")
	file := t.TempDir() + "/token"
	require.NoError(t, os.WriteFile(file, []byte(testJoinToken+"\n"), 0o600))
	token := []string{"--token", testJoinToken}
	key := []string{"--repo-key", "/nonexistent"} // read after the root check
	with := func(more ...string) []string { return append([]string{"--token", testJoinToken}, more...) }

	for name, tc := range map[string]struct {
		args []string
		code int
		want string
	}{
		"complete":               {token, 1, "run as root (sudo)"},
		"token file":             {[]string{"--token-file", file}, 1, "run as root (sudo)"},
		"every option":           {with("--with-host", testHostToken, "--host-login", "alice", "--host-name", "web-1", "--ssh-addr", ":2022", "--repo", "file:///srv/repo", key[0], key[1], "--version", "1.4.2"), 1, "run as root (sudo)"},
		"https repository":       {with("--repo", "https://mirror.example.test/werbot/"), 1, "run as root (sudo)"},
		"no token":               {nil, 2, "missing --token"},
		"two tokens":             {with("--token-file", file), 2, "not both"},
		"unknown option":         {with("--bogus"), 2, "unknown option --bogus"},
		"option=value":           {[]string{"--token=" + testJoinToken}, 2, "unexpected argument"},
		"bare token":             {[]string{testJoinToken}, 2, "unexpected argument"},
		"no value":               {[]string{"--token"}, 2, "--token needs a value"},
		"option as value":        {[]string{"--token", "--with-host", testHostToken}, 2, "--token needs a value"},
		"tokens swapped":         {[]string{"--token", testHostToken, "--with-host", testJoinToken}, 2, "not a gateway token"},
		"gateway token for host": {with("--with-host", testJoinToken), 2, "not a host token"},
		"token with a line":      {[]string{"--token", testJoinToken + "\nX=1"}, 2, "not a gateway token"},
		"host option alone":      {with("--host-name", "web-1"), 2, "need --with-host"},
		"host name":              {with("--with-host", testHostToken, "--host-name", "Web_1"), 2, "--host-name"},
		"host login":             {with("--with-host", testHostToken, "--host-login", "al'ice"), 2, "--host-login"},
		"long host name":         {with("--with-host", testHostToken, "--host-name", strings.Repeat("a", 64)), 2, "--host-name"},
		"ssh address":            {with("--ssh-addr", "2022"), 2, "--ssh-addr"},
		"version":                {with("--version", "1.5"), 2, "--version"},
		"http repository":        {with("--repo", "http://mirror.example.test"), 2, "--repo"},
		"repository options":     {with("--repo", "https://mirror.example.test [trusted=yes]"), 2, "--repo"},
		"repository with a line": {with("--repo", "https://mirror.example.test\ngpgcheck=0"), 2, "--repo"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := runScript(t, script, tc.args...)
			assert.Equal(t, tc.code, code, out)
			assert.Contains(t, out, tc.want)
			assert.Equal(t, tc.code == 2, strings.Contains(out, "usage: "), out)
			assert.NotContains(t, out, testJoinToken[:20])
			assert.NotContains(t, out, testHostToken[:20])
		})
	}
}

// No line turns a signature check off; TestInstallRepository of package deploy
// covers the ones that turn them on.
func TestInstallScriptChecksSignatures(t *testing.T) {
	assert.NotRegexp(t, `(?i)trusted=|nogpg|gpgcheck=0|allow-?unauthenticated(=true| )|insecure(repositories)?=true|--insecure`, deploy.InstallScript)
}

// sudo puts the whole command line into SUDO_COMMAND; the commands of the script do not get it.
func TestInstallScriptEnvironment(t *testing.T) {
	t.Setenv("SUDO_COMMAND", "/bin/sh -s -- --token "+testJoinToken)
	code, out := runScript(t, "env\n")
	require.Equal(t, 0, code)
	require.Contains(t, out, testJoinToken, "positive control")
	code, out = runScript(t, scriptFunctions(t)+"\nenv\n")
	assert.Equal(t, 0, code)
	assert.NotContains(t, out, testJoinToken)
}

func TestInstallScriptPlainHTTP(t *testing.T) {
	for url, passes := range map[string]bool{
		"https://ui.example.test":         true,
		"http://127.0.0.1:8080":           true,
		"http://127.0.0.1":                true,
		"http://localhost:8080":           true,
		"http://[::1]:8080/werbot":        true,
		"http://ui.example.test":          false,
		"http://127.0.0.1.example.test":   false,
		"http://localhost.example.test":   false,
		"http://localhost@ui.example.com": false,
		"http://10.0.0.1:8080":            false,
		"http://[::2]":                    false,
		"@WERBOT_URL@":                    false, // the file of the repository
	} {
		code, out := runScript(t, servedScript(t, url, "1.5.0"), "--token", testJoinToken)
		assert.Equal(t, 1, code, url)
		assert.Equal(t, passes, strings.Contains(out, "run as root (sudo)"), "%s: %s", url, out)
	}
	_, out := runScript(t, servedScript(t, "http://ui.example.test", "1.5.0"), "--token", testJoinToken)
	assert.Contains(t, out, "clear text")
}

// A server without a package key refuses at once, unless the caller names one.
func TestInstallScriptNoKey(t *testing.T) {
	rec := httptest.NewRecorder()
	installScriptHandler("https://ui.example.test", "1.5.0", "").ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
	script := rec.Body.String()
	code, out := runScript(t, script, "--token", testJoinToken, "--repo-key", "/nonexistent")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "run as root (sudo)")
	code, out = runScript(t, script, "--token", testJoinToken)
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "built without the key of the package repository")
}

func TestInstallScriptHostName(t *testing.T) {
	functions := scriptFunctions(t)
	for host, want := range map[string]string{
		"web-1":                          "web-1",
		"Web_01.corp.example":            "web-01",
		"db server":                      "db-server",
		strings.Repeat("a", 80) + ".lan": strings.Repeat("a", 63),
		"":                               "",
	} {
		code, out := runScript(t, functions+"\nresource_name \"$1\"\n", host)
		assert.Equal(t, 0, code)
		assert.Equal(t, want, strings.TrimSuffix(out, "\n"), host)
	}
}

// A download that stops early runs nothing: only the last line starts the work.
func TestInstallScriptTruncated(t *testing.T) {
	script := servedScript(t, "https://ui.example.test", "1.5.0")
	code, out := runScript(t, script, "--bogus")
	require.Equal(t, 2, code)
	require.Contains(t, out, "unknown option")
	last := strings.LastIndex(script, "\nmain ")
	for cut := 0; cut <= last; cut += 499 { // a prime: the cuts fall anywhere in a line
		_, out := runScript(t, script[:cut], "--bogus")
		require.NotContains(t, out, "unknown option", "cut at byte %d", cut)
	}
	_, out = runScript(t, script[:last], "--bogus")
	require.Empty(t, out)
}
