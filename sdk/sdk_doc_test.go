package sdk_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sdkDoc = "../docs/sdk.md"

// sdkPackages are the frozen sdk packages; sdktest is outside the freeze.
var sdkPackages = []string{".", "gateway", "secrets", "audit", "recordings"}

// export is one exported name of a frozen sdk package: a type, func, const
// or var (iface empty), or a method of an exported interface. Names outside
// sdk carry their package: "secrets.Ref".
type export struct{ iface, name string }

func sdkExports(t *testing.T) []export {
	t.Helper()
	var out []export
	for _, dir := range sdkPackages {
		qual := func(n string) string { return n }
		if dir != "." {
			qual = func(n string) string { return dir + "." + n }
		}
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			require.NoError(t, err)
			out = append(out, fileExports(f, qual)...)
		}
	}
	return out
}

func fileExports(f *ast.File, qual func(string) string) []export {
	var out []export
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.IsExported() {
				out = append(out, export{name: qual(d.Name.Name)})
			}
		case *ast.GenDecl:
			out = append(out, specExports(d.Specs, qual)...)
		}
	}
	return out
}

func specExports(specs []ast.Spec, qual func(string) string) []export {
	var out []export
	for _, s := range specs {
		switch s := s.(type) {
		case *ast.ValueSpec:
			for _, n := range s.Names {
				if n.IsExported() {
					out = append(out, export{name: qual(n.Name)})
				}
			}
		case *ast.TypeSpec:
			if !s.Name.IsExported() {
				continue
			}
			out = append(out, export{name: qual(s.Name.Name)})
			if it, ok := s.Type.(*ast.InterfaceType); ok {
				out = append(out, methodExports(qual(s.Name.Name), it)...)
			}
		}
	}
	return out
}

func methodExports(iface string, it *ast.InterfaceType) []export {
	var out []export
	for _, m := range it.Methods.List {
		for _, n := range m.Names {
			if n.IsExported() {
				out = append(out, export{iface: iface, name: n.Name})
			}
		}
	}
	return out
}

var codeSpan = regexp.MustCompile("`[^`]+`")

// spanWords returns the dotted words inside the code spans of text:
// `Host.SafeHTTP()` is Host.SafeHTTP.
func spanWords(text string) []string {
	var out []string
	for _, span := range codeSpan.FindAllString(text, -1) {
		out = append(out, strings.FieldsFunc(span, func(r rune) bool {
			return r != '.' && r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})...)
	}
	return out
}

// spanNames returns every identifier of the code spans of text and every
// pair joined by a dot, so `secrets.Ref.Scheme` names secrets.Ref,
// Ref.Scheme, Ref and Scheme.
func spanNames(text string) map[string]bool {
	out := map[string]bool{}
	for _, word := range spanWords(text) {
		parts := strings.Split(word, ".")
		for i, p := range parts {
			out[p] = true
			if i > 0 {
				out[parts[i-1]+"."+p] = true
			}
		}
	}
	return out
}

func readDoc(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(sdkDoc)
	require.NoError(t, err)
	return string(raw)
}

func TestSDKDocCoversExported(t *testing.T) {
	doc := readDoc(t)
	lines := strings.Split(doc, "\n")
	require.Greater(t, len(lines), 2)
	assert.Equal(t, "Status: v1 (frozen)", lines[1], "the second line marks the frozen sdk (scripts/sdk-apidiff.sh)")
	assert.LessOrEqual(t, len(lines), 301, "docs pages stay at 300 lines or fewer")

	all := spanNames(doc)
	perLine := make([]map[string]bool, len(lines))
	for i, l := range lines {
		perLine[i] = spanNames(l)
	}
	exports := sdkExports(t)
	assert.Greater(t, len(exports), 300, "the parser sees the sdk")
	for _, e := range exports {
		if e.iface == "" {
			assert.True(t, all[e.name], "docs/sdk.md does not name `%s`", e.name)
			continue
		}
		// A method is named with its interface: `Iface.Method`, or both on one line.
		local := e.iface[strings.LastIndex(e.iface, ".")+1:]
		covered := all[local+"."+e.name] || slices.ContainsFunc(perLine, func(n map[string]bool) bool {
			return n[e.iface] && n[e.name]
		})
		assert.True(t, covered, "docs/sdk.md does not name method %s.%s", e.iface, e.name)
	}
}

// docSection is the text under the "## title" heading of doc up to the next
// "## " heading.
func docSection(t *testing.T, doc, title string) string {
	t.Helper()
	_, rest, ok := strings.Cut(doc, "\n## "+title+"\n")
	require.True(t, ok, "docs/sdk.md has no section %q", title)
	section, _, _ := strings.Cut(rest, "\n## ")
	return section
}

// TestSDKDocClassification checks that the tables of the two interface
// sections of docs/sdk.md list exactly the sealed and the module interfaces
// of TestSDKInterfacesClassified.
func TestSDKDocClassification(t *testing.T) {
	doc := readDoc(t)
	ifaces := sdkInterfaces(t)
	for title, want := range map[string][]string{"Implemented by Werbot": sealed, "Implemented by modules": module} {
		var got []string
		for line := range strings.SplitSeq(docSection(t, doc, title), "\n") {
			// A table row names its interface in the first cell.
			if !strings.HasPrefix(line, "| `") {
				continue
			}
			name := spanWords(line)[0]
			_, ok := ifaces[name]
			assert.True(t, ok, "section %q: %s is not an sdk interface", title, name)
			got = append(got, name)
		}
		assert.ElementsMatch(t, want, got, "section %q", title)
	}
}
