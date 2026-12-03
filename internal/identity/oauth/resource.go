package oauth

import (
	"github.com/zitadel/oidc/v3/pkg/oidc"
)

// Resource indicators (RFC 8707): a URL client asks for MCPResource on
// /oauth/authorize and on the code exchange; werbot-cli never names one.
// withReqInfo records every resource parameter, so a repeated one is seen.

// resourceOK reports whether the resource parameters sent name want: none
// when want is ""; exactly want once otherwise, or none when optional.
func resourceOK(sent []string, want string, optional bool) bool {
	if len(sent) == 0 {
		return want == "" || optional
	}
	return want != "" && len(sent) == 1 && sent[0] == want
}

func errInvalidTarget() *oidc.Error {
	return oidc.ErrInvalidTarget().WithDescription("resource must be the MCP endpoint, once, and only with scope mcp")
}

// refreshResource is the resource a refresh of clientID may name: the MCP
// resource for a URL client, none for werbot-cli.
func (s *storage) refreshResource(clientID string) string {
	if clientID == ClientCLI {
		return ""
	}
	return s.mcpResource
}
