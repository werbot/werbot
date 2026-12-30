package dbx_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// repoRoot is the module root, seen from internal/platform/dbx.
const repoRoot = "../../.."

// dbxImport is the import path whose System and SystemAsync calls are pinned.
const dbxImport = `"github.com/werbot/werbot/internal/platform/dbx"`

// reasonArg is the index of the reason argument of each pinned function.
var reasonArg = map[string]int{"System": 2, "SystemAsync": 1, "AsSystem": 2}

// skipDirs hold test harnesses that open test-local system transactions.
// Only this test skips them: the werbot-system-callers lint rule still
// covers their non-test files, except pkg/werbot/werbottest/tenant.go
// (werbottest.System), which .golangci.yml excludes from that rule (Ruling
// T7) and which is reviewed by hand.
var skipDirs = []string{"internal/platform/db/dbtest", "pkg/werbot/werbottest", "test"}

// callerLine is one entry of the system_callers block of .golangci.yml: the
// files directly in one package directory, then the reasons it may use.
var callerLine = regexp.MustCompile(`^- \{ path: '\^([a-z0-9_/]+)/\[\^/\]\+\$', text: werbot-system-callers \} #((?: Reason[A-Za-z]+)+)$`)

// callers maps a package directory to the reasons it passes or may pass.
type callers map[string]map[string]bool

func (c callers) add(dir, reason string) {
	if c[dir] == nil {
		c[dir] = map[string]bool{}
	}
	c[dir][reason] = true
}

// TestSystemCallersList pins who may open a werbot_system transaction: the
// packages calling dbx.System or dbx.SystemAsync (non-test code, outside the
// test harnesses) equal the system_callers block of .golangci.yml, and each
// call passes a declared dbx.Reason constant listed for its package; each
// listed reason is passed by some call of its package.
func TestSystemCallersList(t *testing.T) {
	declared := reasonConsts(t)
	listed := listedCallers(t, declared)
	found, errs := codeCallers(t, declared)
	for _, e := range errs {
		t.Error(e)
	}
	missing(t, found, listed, "%s calls dbx.System but is not in system_callers",
		"%s uses dbx.%s, not listed for it in system_callers")
	missing(t, listed, found, "%s is in system_callers but makes no dbx.System call",
		"%s lists dbx.%s in system_callers but never passes it")
}

// missing reports every directory and reason of a that b lacks.
func missing(t *testing.T, a, b callers, dirMsg, reasonMsg string) {
	t.Helper()
	for _, dir := range slices.Sorted(maps.Keys(a)) {
		if b[dir] == nil {
			t.Errorf(dirMsg, dir)
			continue
		}
		for _, r := range slices.Sorted(maps.Keys(a[dir])) {
			if !b[dir][r] {
				t.Errorf(reasonMsg, dir, r)
			}
		}
	}
}

// reasonConsts are the Reason constants declared in dbx.go.
func reasonConsts(t *testing.T) map[string]bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "dbx.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	out := map[string]bool{}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			v := s.(*ast.ValueSpec)
			if id, ok := v.Type.(*ast.Ident); ok && id.Name == "Reason" {
				out[v.Names[0].Name] = true
			}
		}
	}
	require.NotEmpty(t, out, "no Reason constants in dbx.go")
	return out
}

// listedCallers reads the system_callers block of .golangci.yml.
func listedCallers(t *testing.T, declared map[string]bool) callers {
	t.Helper()
	cfg, err := os.ReadFile(filepath.Join(repoRoot, ".golangci.yml"))
	require.NoError(t, err)
	_, rest, ok := strings.Cut(string(cfg), "# system_callers:begin\n")
	require.True(t, ok, "no system_callers block in .golangci.yml")
	block, _, ok := strings.Cut(rest, "# system_callers:end")
	require.True(t, ok, "system_callers block in .golangci.yml has no end marker")
	out := callers{}
	for line := range strings.Lines(block) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := callerLine.FindStringSubmatch(line)
		require.NotNilf(t, m, "system_callers line %q does not match %s", line, callerLine)
		require.NotContainsf(t, out, m[1], "%s listed twice in system_callers", m[1])
		out[m[1]] = map[string]bool{}
		for r := range strings.FieldsSeq(m[2]) {
			assert.Truef(t, declared[r], "system_callers lists %s for %s: not a dbx.Reason constant", r, m[1])
			out.add(m[1], r)
		}
	}
	return out
}

// codeCallers scans every non-test Go file of the module for dbx.System and
// dbx.SystemAsync; errs are calls whose reason is not a declared constant
// selector, and uses of the functions other than a call.
func codeCallers(t *testing.T, declared map[string]bool) (callers, []string) {
	t.Helper()
	found := callers{}
	var errs []string
	err := filepath.WalkDir(repoRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return skipDir(path, d, err)
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(repoRoot, path)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(filepath.Dir(rel))
		for _, c := range fileCalls(f, declared) {
			if c.err != "" {
				errs = append(errs, fmt.Sprintf("%s:%d: %s", rel, fset.Position(c.pos).Line, c.err))
				continue
			}
			found.add(dir, c.reason)
		}
		return nil
	})
	require.NoError(t, err)
	return found, errs
}

// skipDir passes walk errors through and skips hidden, dependency, testdata
// and test-harness directories.
func skipDir(path string, d fs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(repoRoot, path)
	if err != nil {
		return err
	}
	name := d.Name()
	if rel != "." && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" ||
		slices.Contains(skipDirs, filepath.ToSlash(rel))) {
		return filepath.SkipDir
	}
	return nil
}

// call is one pinned use of a file: its reason constant, or an error.
type call struct {
	pos         token.Pos
	reason, err string
}

// fileCalls finds the dbx.System and dbx.SystemAsync uses of f.
func fileCalls(f *ast.File, declared map[string]bool) []call {
	names := dbxNames(f)
	if names["."] {
		return []call{{pos: f.Package, err: "dot import of dbx hides its System calls"}}
	}
	if len(names) == 0 {
		return nil
	}
	var out []call
	called := map[*ast.SelectorExpr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, idx := pinned(n.Fun, names); sel != nil {
				called[sel] = true
				c := callReason(n.Args[idx], names, sel.Sel.Name, declared)
				c.pos = n.Pos()
				out = append(out, c)
			}
		case *ast.SelectorExpr:
			if sel, _ := pinned(n, names); sel != nil && !called[sel] {
				out = append(out, call{pos: n.Pos(), err: "dbx." + sel.Sel.Name + " used other than in a call"})
			}
		}
		return true
	})
	return out
}

// dbxNames are the local names of every dbx import of f.
func dbxNames(f *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, imp := range f.Imports {
		switch {
		case imp.Path.Value != dbxImport:
		case imp.Name != nil:
			names[imp.Name.Name] = true
		default:
			names["dbx"] = true
		}
	}
	return names
}

// pinned returns e as a selector of a pinned dbx function, with the index of
// its reason argument.
func pinned(e ast.Expr, names map[string]bool) (*ast.SelectorExpr, int) {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return nil, 0
	}
	idx, ok := reasonArg[sel.Sel.Name]
	if x, isIdent := sel.X.(*ast.Ident); !ok || !isIdent || !names[x.Name] {
		return nil, 0
	}
	return sel, idx
}

// callReason is the reason of a pinned call: a selector of a declared
// dbx.Reason constant, nothing else.
func callReason(arg ast.Expr, names map[string]bool, fn string, declared map[string]bool) call {
	if sel, ok := arg.(*ast.SelectorExpr); ok {
		if x, ok := sel.X.(*ast.Ident); ok && names[x.Name] && declared[sel.Sel.Name] {
			return call{reason: sel.Sel.Name}
		}
	}
	return call{err: "dbx." + fn + " reason is not a dbx.Reason constant"}
}
