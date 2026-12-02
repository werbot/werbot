package parity

import (
	"io/fs"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	testName = regexp.MustCompile(`Test[A-Za-z0-9_]+`)
	tsFile   = regexp.MustCompile(`web/[\w./-]+\.(?:spec|redteam)\.ts`)
	mdLink   = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	testFunc = regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(`)
	nonSlug  = regexp.MustCompile(`[^a-z0-9 _-]`)
)

// notBuilt maps the Phase 3 parity rows that are not built in Community to
// the docs link that says so.
var notBuilt = map[int]string{
	26: "](../vault.md#enterprise)",
	27: "](../databases.md#not-in-scope)",
}

// rows returns the cells of each table row under the "## <section>" heading.
func rows(t *testing.T, doc, section string) [][]string {
	t.Helper()
	var out [][]string
	in := false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "## ") {
			in = strings.TrimPrefix(line, "## ") == section
			continue
		}
		if !in || !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "| "), " | ")
		if strings.HasPrefix(cells[0], "---") || cells[0] == "#" || cells[0] == "Failure" {
			continue
		}
		out = append(out, cells)
	}
	return out
}

// repo opens the repository root; reads cannot leave it.
func repo(t *testing.T) *os.Root {
	t.Helper()
	r, err := os.OpenRoot("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// testSources joins every *_test.go file of the repository (build tags ignored).
func testSources(t *testing.T, r *os.Root) string {
	t.Helper()
	var sb strings.Builder
	err := fs.WalkDir(r.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || d.Name() == ".superpowers") {
			return fs.SkipDir
		}
		if strings.HasSuffix(p, "_test.go") {
			b, err := fs.ReadFile(r.FS(), p)
			if err != nil {
				return err
			}
			sb.Write(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

// slugs returns the heading anchors of the repository file page.
func slugs(t *testing.T, r *os.Root, page string) map[string]bool {
	t.Helper()
	b, err := fs.ReadFile(r.FS(), page)
	if err != nil {
		t.Fatalf("linked page %s: %v", page, err)
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if h := strings.TrimLeft(line, "#"); h != line && strings.HasPrefix(h, " ") {
			s := nonSlug.ReplaceAllString(strings.ToLower(strings.TrimSpace(h)), "")
			out[strings.ReplaceAll(s, " ", "-")] = true
		}
	}
	return out
}

// checkParityRows checks that section has want rows numbered 1..want,
// each with a proof, and returns them.
func checkParityRows(t *testing.T, doc, section string, want int) [][]string {
	t.Helper()
	parity := rows(t, doc, section)
	if len(parity) != want {
		t.Fatalf("%s table has %d rows, want %d", section, len(parity), want)
	}
	for i, r := range parity {
		if n, err := strconv.Atoi(r[0]); err != nil || n != i+1 {
			t.Errorf("%s row %d is numbered %q", section, i+1, r[0])
		}
		if len(r) != 3 || strings.TrimSpace(r[2]) == "" {
			t.Errorf("%s row %d has no proof", section, i+1)
		}
	}
	return parity
}

// checkPhase3Proofs: rows 26 and 27 link the page that says they are not
// built in Community (notBuilt); every other row names a test.
func checkPhase3Proofs(t *testing.T, parity [][]string) {
	t.Helper()
	for i, r := range parity {
		proof := r[len(r)-1]
		if link, ok := notBuilt[i+1]; ok {
			if !strings.Contains(proof, link) {
				t.Errorf("Phase 3 parity row %d does not link %s", i+1, link[2:len(link)-1])
			}
		} else if !testName.MatchString(proof) {
			t.Errorf("Phase 3 parity row %d has no test", i+1)
		}
	}
}

func checkFailureRows(t *testing.T, doc, section string, want int) {
	t.Helper()
	failures := rows(t, doc, section)
	if len(failures) != want {
		t.Fatalf("%s has %d rows, want %d", section, len(failures), want)
	}
	for i, r := range failures {
		if len(r) != 2 || !testName.MatchString(r[1]) && !tsFile.MatchString(r[1]) {
			t.Errorf("%s row %d has no test", section, i+1)
		}
	}
}

func TestParityTableReferencesRealTests(t *testing.T) {
	r := repo(t)
	b, err := fs.ReadFile(r.FS(), "docs/maintainers/parity.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	checkParityRows(t, doc, "Parity", 25)
	checkFailureRows(t, doc, "Failure matrix", 9)
	checkPhase3Proofs(t, checkParityRows(t, doc, "Phase 3 parity", 27))
	checkFailureRows(t, doc, "Phase 3 failure matrix", 11)

	declared := map[string]bool{}
	for _, m := range testFunc.FindAllStringSubmatch(testSources(t, r), -1) {
		declared[m[1]] = true
	}
	for _, name := range testName.FindAllString(doc, -1) {
		if !declared[name] {
			t.Errorf("test %s not found", name)
		}
	}
	for _, f := range tsFile.FindAllString(doc, -1) {
		if _, err := r.Stat(f); err != nil {
			t.Errorf("file %s not found", f)
		}
	}
}

// TestMaintainerDocsLinksResolve: every relative link of the maintainer pages
// names a repository file and, with an anchor, one of its headings.
func TestMaintainerDocsLinksResolve(t *testing.T) {
	r := repo(t)
	for _, page := range []string{"docs/maintainers/parity.md", "docs/maintainers/beta-release.md", "docs/maintainers/release-v1.md"} {
		b, err := fs.ReadFile(r.FS(), page)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range mdLink.FindAllStringSubmatch(string(b), -1) {
			checkLink(t, r, page, m[1])
		}
	}
}

// checkLink checks link of page; links with a scheme are not checked.
func checkLink(t *testing.T, r *os.Root, page, link string) {
	t.Helper()
	target, anchor, _ := strings.Cut(link, "#")
	if strings.Contains(target, "://") {
		return
	}
	file := page
	if target != "" {
		file = path.Join(path.Dir(page), target)
	}
	if _, err := r.Stat(file); err != nil {
		t.Errorf("%s: link %s: %v", page, link, err)
		return
	}
	if anchor != "" && !slugs(t, r, file)[anchor] {
		t.Errorf("%s: link %s: anchor not found", page, link)
	}
}
