//go:build unix

package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// fixture is a module with every kind of test function that go test runs, also
// one name in both test packages of a directory and a name that is the prefix
// of another one. FuzzD is indented: test/parity takes a Fuzz function at the
// start of a line for one of this repository.
var fixture = map[string]string{
	"go.mod": "module fixture\n\ngo 1.25\n",
	"a_test.go": `package fixture

import (
	"fmt"
	"testing"
)

func TestA(t *testing.T)    {}
func TestAB(t *testing.T)   {}
func TestC(t *testing.T)    {}
	func FuzzD(f *testing.F)    { f.Add(1); f.Fuzz(func(t *testing.T, i int) {}) }
func Example()              { fmt.Println("e"); // Output: e
}
`,
	"b_test.go": `package fixture_test

import "testing"

func TestC(t *testing.T) {}
func TestE(t *testing.T) {}
`,
}

// noDatabase is a TestMain that gives up before the tests are listed.
const noDatabase = `package fixture

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(*testing.M) {
	fmt.Println("no database")
	os.Exit(1)
}
`

func shardRun(t *testing.T, dir, shard string) (string, error) {
	t.Helper()
	script, err := filepath.Abs("test-shard.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, shard, ".", "-count=1", "-v") //nolint:gosec // G204: the script of this directory
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// module writes the fixture into its own directory.
func module(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range fixture {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

var started = regexp.MustCompile(`(?m)^=== RUN +([^/\n]+)$`)

// ran returns the sorted names of the tests that the shard ran.
func ran(t *testing.T, dir, shard string) []string {
	t.Helper()
	out, err := shardRun(t, dir, shard)
	if err != nil {
		t.Fatalf("shard %q: %v\n%s", shard, err, out)
	}
	var got []string
	for _, m := range started.FindAllStringSubmatch(out, -1) {
		got = append(got, m[1])
	}
	slices.Sort(got)
	return got
}

func TestShardsRunEveryTestOnce(t *testing.T) {
	dir := module(t)
	all := ran(t, dir, "") // no shard: the whole package
	want := []string{"Example", "FuzzD", "TestA", "TestAB", "TestC", "TestC", "TestE"}
	if !slices.Equal(all, want) {
		t.Fatalf("whole package ran %v, want %v", all, want)
	}
	var sharded []string
	for _, shard := range []string{"1/3", "2/3", "3/3"} {
		got := ran(t, dir, shard)
		if len(got) == 0 {
			t.Errorf("shard %s ran nothing", shard)
		}
		sharded = append(sharded, got...)
	}
	slices.Sort(sharded)
	if !slices.Equal(sharded, want) {
		t.Errorf("the shards ran %v, want %v", sharded, want)
	}
}

func TestShardsRefuse(t *testing.T) {
	dir := module(t)
	for shard, msg := range map[string]string{
		"7/7": "is empty",
		"4/3": "bad shard",
		"x":   "bad shard",
	} {
		if out, err := shardRun(t, dir, shard); err == nil || !strings.Contains(out, msg) {
			t.Errorf("shard %s: err %v, want %q in\n%s", shard, err, msg, out)
		}
	}

	// a list that cannot be read fails the run and says why
	if err := os.WriteFile(filepath.Join(dir, "c_test.go"), []byte(noDatabase), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := shardRun(t, dir, "1/3"); err == nil || !strings.Contains(out, "no database") {
		t.Errorf("a list that cannot be read: err %v in\n%s", err, out)
	}
}
