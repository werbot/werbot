package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/supportaccess"
)

// supportPaths says for each pattern of the public mux what support may do. own: with
// the role member; approved: not with an emergency access, and with an event before
// the first byte. A new path needs a line here, and one in paths of
// internal/supportaccess unless it stays closed.
var supportPaths = map[string]string{
	"/":                                     "open",
	"/healthz":                              "open",
	"/readyz":                               "open",
	"/install.sh":                           "open",
	"/.well-known/":                         "open",
	"/.well-known/oauth-protected-resource": "open",
	"/.well-known/oauth-protected-resource/mcp": "open",
	"/oauth/":                         "open",
	"GET /oauth/mcp-client":           "open",
	"/api/oidc/":                      "open",
	"/api/sso/":                       "open",
	"/saml/":                          "open",
	"GET /api/terminal":               "own",
	"GET /api/recordings/{file}":      "approved",
	"GET /api/sessions/{id}/live":     "approved",
	"GET /api/sessions/{id}/moderate": "closed",
	"GET /api/exports/{id}":           "closed",
	"GET /api/mcp-upstream/callback":  "closed",
	"GET /v1/ssh/{pool_id}":           "closed",
}

// otherMuxes are the files and directories whose mux is not the public one, and why the
// gate does not see their patterns.
var otherMuxes = map[string]string{
	"internal/app/serve_run.go":              "/metrics, on a listener of its own",
	"internal/gateway/":                      "the gateway: no sessions of people",
	"internal/tunnel/":                       "gateways only (mTLS)",
	"internal/relay/relay.go":                "replicas only (mTLS)",
	"internal/webui/":                        "a proxy in front of the server",
	"internal/modules/handle.go":             "modules: closed but for the option support and the public metadata of SAML",
	"internal/connector/mcp/mcptest/":        "a test server",
	"internal/e2e/cloudapi/":                 "a test server",
	"internal/identity/oidclogin/oidctest/":  "a test server",
	"internal/session/recstore/fakes3/":      "a test server",
	"internal/identity/oauth/provider.go":    "under /oauth/ and /.well-known/",
	"internal/identity/oidclogin/handler.go": "under /api/oidc/",
	"internal/identity/sso/handler.go":       "under /api/sso/",
	"internal/session/samlhttp.go":           "under /saml/",
	"internal/relay/ws.go":                   "the same three patterns as in serve_routes.go",
	"internal/app/testdata/logprobe/":        "a module for TestProcessLog, not in the product",
	"internal/platform/logging/org.go":       "no mux: Handle of a slog.Handler, which writes a line of the log",
}

// sourceFiles calls fn with every file of the server that is no test.
func sourceFiles(t *testing.T, fn func(rel string, fset *token.FileSet, f *ast.File)) {
	t.Helper()
	const root = "../.."
	for _, dir := range []string{"internal", "pkg", "cmd"} {
		require.NoError(t, filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			fn(filepath.ToSlash(rel), fset, f)
			return err
		}))
	}
}

// mountedPatterns are the patterns that f mounts, by position; "" for one that is not
// known here. A service of Connect is mounted by its handler alone, without a pattern.
func mountedPatterns(fset *token.FileSet, f *ast.File) map[string]string {
	out := map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Handle" || sel.Sel.Name == "HandleFunc") {
			out[fset.Position(call.Pos()).String()] = constText(call.Args[0])
		}
		return true
	})
	return out
}

// constText is the value of a pattern in the source, "" when it is not a literal or one
// with mcpPath.
func constText(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.BasicLit:
		s, _ := strconv.Unquote(e.Value)
		return s
	case *ast.BinaryExpr:
		if x, y := constText(e.X), constText(e.Y); x != "" && y != "" {
			return x + y
		}
	case *ast.Ident:
		if e.Name == "mcpPath" {
			return mcpPath
		}
	}
	return ""
}

// decidesEveryPath checks that decisions has every pattern that the public mux gets and no
// other one; what names the question in a failure.
func decidesEveryPath(t *testing.T, decisions map[string]string, what string) {
	t.Helper()
	mounted, others := map[string]bool{}, map[string]bool{}
	sourceFiles(t, func(rel string, fset *token.FileSet, f *ast.File) {
		patterns := mountedPatterns(fset, f)
		if len(patterns) == 0 {
			return
		}
		for _, other := range slices.Sorted(maps.Keys(otherMuxes)) {
			if strings.HasPrefix(rel, other) {
				others[other] = true
				return
			}
		}
		for at, pattern := range patterns {
			mounted[pattern] = true
			assert.Contains(t, decisions, pattern, "%s: decide %s", at, what)
		}
	})
	for pattern := range decisions {
		assert.True(t, mounted[pattern], "%s has a decision but nobody mounts it", pattern)
	}
	for other := range otherMuxes {
		assert.True(t, others[other], "%s mounts nothing", other)
	}
}

// TestSupportDecidesEveryPath: every pattern that the server mounts has its decision,
// every decision has a pattern, and the gate follows it. The gate has a database that
// does not answer here, so what needs an event is unavailable.
func TestSupportDecidesEveryPath(t *testing.T) {
	decidesEveryPath(t, supportPaths, "what support may do with the path")

	pool, err := pgxpool.New(t.Context(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var role string
	mux := http.NewServeMux()
	for pattern := range supportPaths {
		mux.HandleFunc(pattern, func(_ http.ResponseWriter, r *http.Request) {
			p, _ := principal.From(r.Context())
			role = p.Role
		})
	}
	left := func(context.Context, principal.Principal) (time.Duration, error) { return time.Hour, nil }
	h := supportaccess.Gate(mux, nil, nil, left, pool, slog.New(slog.DiscardHandler))
	want := map[string]struct {
		status int
		role   string
	}{"open": {200, "admin"}, "own": {200, "member"}, "approved": {503, ""}, "closed": {403, ""}}
	staff := principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: principal.RoleAdmin, SupportRequestID: new(uuid.New())}
	for pattern, d := range supportPaths {
		_, path, ok := strings.Cut(pattern, " ")
		if !ok {
			path = pattern
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			role = ""
			res := httptest.NewRecorder()
			h.ServeHTTP(res, httptest.NewRequestWithContext(principal.With(t.Context(), staff), method, strings.NewReplacer("{", "", "}", "").Replace(path), nil))
			assert.Equal(t, want[d].status, res.Code, "%s %s", method, pattern)
			assert.Equal(t, want[d].role, role, "%s %s", method, pattern)
		}
	}
}

// principals are the files that build a principal, and why support is not taken for a
// regular member there: it has SupportRequestID, or it has no role and only names the
// person.
var principals = map[string]string{ //nolint:gosec // names of files, no credentials
	"internal/identity/session.go":      "a cookie session: has SupportRequestID",
	"internal/identity/bearer.go":       "the CLI: has SupportRequestID",
	"internal/mcpremote/run.go":         "/mcp: RunForSession refused support before",
	"internal/app/mcp_creds.go":         "no role: reads the own profile for an assertion",
	"internal/identity/email_change.go": "no role and no organization: names the account",
	"internal/app/recordings.go":        "no role and no person: werbot-server recordings verify, a command and no request",
	"internal/platform/db/dbtest/":      "a test helper",
	"pkg/werbot/werbottest/":            "a test helper",
}

// TestSupportPrincipalsAreDecided: a new place that builds a principal needs a decision,
// because the gate knows support only by SupportRequestID.
func TestSupportPrincipalsAreDecided(t *testing.T) {
	found := map[string]bool{}
	sourceFiles(t, func(rel string, fset *token.FileSet, f *ast.File) {
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || len(lit.Elts) == 0 {
				return true
			}
			sel, ok := lit.Type.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Principal" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "principal" {
				return true
			}
			fields := map[string]bool{}
			for _, e := range lit.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					fields[kv.Key.(*ast.Ident).Name] = true
				}
			}
			for file, why := range principals {
				if strings.HasPrefix(rel, file) {
					found[file] = true
					assert.Equal(t, strings.Contains(why, "has SupportRequestID"), fields["SupportRequestID"], "%s: %s", rel, why)
					if strings.HasPrefix(why, "no role") {
						assert.False(t, fields["Role"], "%s: %s", rel, why)
					}
					return true
				}
			}
			assert.Fail(t, "a principal without a decision", "%s: is it support, and does it have SupportRequestID?", fset.Position(lit.Pos()))
			return true
		})
	})
	for file := range principals {
		assert.True(t, found[file], "%s builds no principal", file)
	}
}
