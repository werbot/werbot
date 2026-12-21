package app

import (
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/werbot/werbot/deploy"
)

var releaseVersion = regexp.MustCompile(`^([0-9]+\.[0-9]+)\.[0-9]+$`)

// installVersion is the gateway version install.sh installs for a server of
// this version: the same release, or on Enterprise its minor, because the
// packages are Community ones and have no Enterprise patch releases. A server
// that is not a release gives "", the newest package.
func installVersion(server string, enterprise bool) string {
	m := releaseVersion.FindStringSubmatch(server)
	switch {
	case m == nil:
		return ""
	case enterprise:
		return m[1]
	}
	return server
}

// installScriptHandler serves deploy/install.sh with the UI address, the
// gateway version and the public key of the package repository filled in. The
// body is the same for everybody and holds no token: the command of the wizard
// passes it.
func installScriptHandler(webURL, version, key string) http.Handler {
	quoted := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	script := strings.NewReplacer(
		"'@WERBOT_URL@'", quoted(webURL),
		"'@WERBOT_VERSION@'", quoted(version),
		"'@WERBOT_KEY@'", quoted(strings.TrimSpace(key)),
	).Replace(deploy.InstallScript)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(script))
	})
}
