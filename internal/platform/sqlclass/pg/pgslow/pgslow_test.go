package pgslow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/proto"
)

func newParser(t *testing.T) *Parser {
	t.Helper()
	p, err := New(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// Both forms are one parser: the files here are those of the go-pgquery in
// go.mod, and README.md says which.
func TestSameParser(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Version}} {{.Dir}}", "github.com/wasilibs/go-pgquery").Output()
	if err != nil {
		t.Fatal(err)
	}
	version, dir, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), " "+version+" ") {
		t.Errorf("README.md does not name go-pgquery %s", version)
	}
	for name, here := range map[string][]byte{"libpg_query.so": library, "memory.wasm": memory} {
		theirs, err := os.ReadFile(filepath.Join(dir, "internal", "wasm", name)) //nolint:gosec // the module cache
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(theirs)
		if sha256.Sum256(here) != sum {
			t.Errorf("%s is not the one of go-pgquery %s", name, version)
		}
		if !strings.Contains(string(readme), hex.EncodeToString(sum[:])) {
			t.Errorf("README.md has another sha256 of %s", name)
		}
	}
}

func TestSameResults(t *testing.T) {
	p := newParser(t)
	for _, sql := range []string{
		"select 1", "select a.b, 'ä' from a where c = $1 -- x", "insert into t values (1, null), (2, U&'\\0041')",
		"create function f() returns int language sql as $$ select 1 $$", "", ";;",
	} {
		scan, err := p.Scan(t.Context(), sql)
		wantScan, wantErr := pgquery.Scan(sql)
		if err != nil || wantErr != nil || !proto.Equal(scan, wantScan) {
			t.Errorf("%q: another scan: %v, %v", sql, err, wantErr)
		}
		tree, err := p.Parse(t.Context(), sql)
		want, wantErr := pgquery.Parse(sql)
		if err != nil || wantErr != nil || !proto.Equal(tree, want) {
			t.Errorf("%q: another tree: %v, %v", sql, err, wantErr)
		}
	}
	for _, sql := range []string{"select from from", "select 'a", "/*"} {
		if _, err := p.Parse(t.Context(), sql); err == nil {
			t.Errorf("%q: no error", sql)
		}
	}
	if _, err := p.Parse(t.Context(), "select 1"); err != nil {
		t.Errorf("after rejected texts: %v", err)
	}
}

// A deadline ends a call that runs, and the collector does not wait for it.
func TestStops(t *testing.T) {
	p := newParser(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := p.Parse(ctx, "select 1"+strings.Repeat("/**/", 16_000))
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	for range 3 {
		start := time.Now()
		runtime.GC()
		if d := time.Since(start); d > time.Second {
			t.Errorf("a collection took %v", d)
		}
	}
	select {
	case err := <-done:
		t.Fatalf("the text ended by itself: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stopped call has no error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call goes on")
	}
	if _, err := newParser(t).Parse(t.Context(), "select 1"); err != nil {
		t.Errorf("another parser: %v", err)
	}
}

// A text that needs more than MemoryLimit fails; other parsers go on.
func TestMemoryLimit(t *testing.T) {
	p := newParser(t)
	if _, err := p.Parse(t.Context(), "set a"+strings.Repeat(".a", 500_000)+" = 1"); err == nil {
		t.Error("no error")
	}
	if n := p.mod.Memory().Size(); n > MemoryLimit {
		t.Errorf("the memory grew to %d bytes", n)
	}
	if _, err := newParser(t).Parse(t.Context(), "select 1"); err != nil {
		t.Errorf("another parser: %v", err)
	}
}
