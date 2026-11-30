package mcp

import (
	"path"
	"regexp"
	"slices"
	"strings"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

// maxProxyName bounds a proxy tool name: MCP clients cap tool names at 128.
const maxProxyName = 128

// toolNameRe is a tool name a pin and a proxy tool accept.
var toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// ValidToolName reports whether a pin and a proxy tool accept the tool
// name: 1–128 of [A-Za-z0-9_.-].
func ValidToolName(name string) bool { return toolNameRe.MatchString(name) }

// Classes returns the classes of tool: those of the first tool_classes rule
// whose pattern matches it (path.Match), else read when the config trusts
// annotations and the server hints read-only, else opaque; ascending, unique.
func Classes(cfg *mcpv1.Config, tool string, readOnlyHint bool) []string {
	for _, r := range cfg.GetToolClasses() {
		if ok, _ := path.Match(r.GetPattern(), tool); ok {
			out := slices.Clone(r.GetClasses())
			slices.Sort(out)
			return slices.Compact(out)
		}
	}
	if cfg.GetTrustAnnotations() && readOnlyHint {
		return []string{string(shellclass.Read)}
	}
	return []string{string(shellclass.Opaque)}
}

// ToolVisible reports whether tools/list shows a tool from a decision on a
// call without arguments: allowed, allowed after an approval, or denied by a
// policy that failed to evaluate (it may read arguments the probe lacks). A
// policy set that does not compile ("error:compile") hides it.
func ToolVisible(allow bool, obligations, reasons []string) bool {
	return allow || slices.Contains(obligations, "approval") || slices.ContainsFunc(reasons, evalError)
}

// evalError reports whether reason marks a policy that failed to evaluate.
func evalError(reason string) bool {
	id, ok := strings.CutPrefix(reason, "error:")
	return ok && id != "" && id != "compile"
}

// ProxyToolName is the name of tool of resource among the proxy tools of the
// Werbot MCP server: "<resource>__<tool>". It is false when tool is not
// 1–128 of [A-Za-z0-9_.-] or the name exceeds 128 characters.
func ProxyToolName(resource, tool string) (string, bool) {
	name := resource + "__" + tool
	if !ValidToolName(tool) || len(name) > maxProxyName {
		return "", false
	}
	return name, true
}
