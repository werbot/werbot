package app

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpserver"
)

// Sizes of the frozen proto surface; when one changes, update
// docs/api-stability.md and this number.
const (
	werbotServices = 40 // services of werbot.v1
	tunnelRPCs     = 28 // rpcs of gateway.v1 TunnelService
	ownTools       = 7  // tools of mcpserver.NewServer, without proxy tools
)

var (
	protoService = regexp.MustCompile(`(?m)^service (\w+)`)
	protoRPC     = regexp.MustCompile(`(?m)^\s*rpc (\w+)`)
	protoPackage = regexp.MustCompile(`(?m)^package ([\w.]+);`)
)

// The internal package between server replicas: outside the freeze and
// outside buf breaking.
const relayPackage = "werbot.relay.v1"

func TestAPIStabilityCoversProto(t *testing.T) {
	raw, err := os.ReadFile("../../docs/api-stability.md")
	require.NoError(t, err)
	doc := string(raw)
	stable, notCovered := docSection(t, doc, "Stable surface"), docSection(t, doc, "Not covered")

	services := protoMatches(t, protoService, "../../proto/werbot/v1/*.proto")
	require.Len(t, services, werbotServices)
	rpcs := protoMatches(t, protoRPC, "../../proto/gateway/v1/tunnel.proto")
	require.Len(t, rpcs, tunnelRPCs)
	tools := serverTools(t)
	require.Len(t, tools, ownTools)
	goPkgs := []string{"github.com/werbot/werbot/sdk", "github.com/werbot/werbot/sdk/audit", "github.com/werbot/werbot/sdk/recordings", "github.com/werbot/werbot/sdk/secrets"}
	for _, name := range slices.Concat(services, rpcs, tools, goPkgs) {
		assert.Contains(t, stable, "`"+name+"`", "stable surface does not name %s", name)
	}

	for _, pkg := range protoMatches(t, protoPackage, protoFiles(t)...) {
		if pkg == relayPackage {
			assert.Contains(t, notCovered, "`"+pkg+"`")
			assert.NotContains(t, stable, "`"+pkg+"`")
			continue
		}
		assert.Contains(t, stable, "`"+pkg+"`", "stable surface does not name package %s", pkg)
	}

	for _, s := range []string{"`deprecated`", "`werbot.v2`", "N-1", "54 `WERBOT_*` variables", "make api-breaking", "`<resource>__<tool>`", "[sdk.md](sdk.md)"} {
		assert.Contains(t, doc, s)
	}

	// buf breaking checks every package but the relay: gateway.v1 is frozen too.
	buf, err := os.ReadFile("../../buf.yaml")
	require.NoError(t, err)
	_, breaking, ok := strings.Cut(string(buf), "\nbreaking:\n")
	require.True(t, ok, "buf.yaml has no breaking section")
	assert.Equal(t, "  use: [FILE]\n  ignore:\n    - proto/werbot/relay\n", breaking)
}

// docSection is the text under the "## title" heading of doc, up to the next
// "## " heading.
func docSection(t *testing.T, doc, title string) string {
	t.Helper()
	_, rest, ok := strings.Cut(doc, "\n## "+title+"\n")
	require.True(t, ok, "docs/api-stability.md has no section %q", title)
	section, _, _ := strings.Cut(rest, "\n## ")
	return section
}

// protoMatches is the sorted, unique first group of re over the files of
// the glob patterns.
func protoMatches(t *testing.T, re *regexp.Regexp, patterns ...string) []string {
	t.Helper()
	var out []string
	for _, p := range patterns {
		files, err := filepath.Glob(p)
		require.NoError(t, err)
		require.NotEmpty(t, files, p)
		for _, f := range files {
			raw, err := os.ReadFile(f) //nolint:gosec // repo proto path from a fixed glob
			require.NoError(t, err)
			for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
				out = append(out, m[1])
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// protoFiles is every .proto file under proto/.
func protoFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir("../../proto", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".proto") {
			files = append(files, path)
		}
		return err
	})
	require.NoError(t, err)
	return files
}

// serverTools lists the tools of mcpserver.NewServer over an in-memory
// transport; without a run the list has no proxy tools.
func serverTools(t *testing.T) []string {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewServer(listOnly{}, mcpserver.ServerOptions{Logger: slog.New(slog.DiscardHandler)}).Connect(t.Context(), st, nil)
	require.NoError(t, err)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "api-stability", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
	names := toolNames(t, cs)
	require.NotEmpty(t, names)
	return names
}

// listOnly is a Backend for listing tools: no tool is called, so the
// embedded Backend stays nil; NewServer reads only API.
type listOnly struct{ mcpserver.Backend }

func (listOnly) API() mcpserver.AgentAPI { return mcpserver.AgentAPI{} }
