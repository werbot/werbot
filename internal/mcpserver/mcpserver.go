// Package mcpserver holds the MCP tools of an agent run over a Backend
// (NewServer), with the approved tools of mcp resources as proxy tools
// "<resource>__<tool>", and werbot mcp: the server on stdio that acts as one
// agent run of the logged-in sponsor. The run starts on the first tools/call
// or tools/list and ends when stdin closes. stdout carries only JSON-RPC;
// logs go to slog.
package mcpserver

import (
	"cmp"
	"strings"
	"time"

	"github.com/werbot/werbot/internal/clientauth"
	"github.com/werbot/werbot/internal/connectcli"
)

// Options configure Run. Profile is the sponsor's profile or an agent
// profile (Profile.Agent set); Agent names the agent, else the client does.
type Options struct {
	Profile       *clientauth.Profile
	Agent, Reason string
	Dial          connectcli.Dialer // nil: connectcli.Dial

	pendingAfter time.Duration // 0: dbquery.PendingAfter; tests shrink it
}

// AgentName is flag when set; else client in lower case with every byte
// outside [a-z0-9_-] replaced by "-", leading "-" and "_" trimmed (an agent
// name starts with a letter or digit), cut to 63; empty: "agent".
func AgentName(flag, client string) string {
	if flag != "" {
		return flag
	}
	name := strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' {
			return r
		}
		return '-'
	}, strings.ToLower(client))
	name = strings.TrimLeft(name, "-_")
	return cmp.Or(name[:min(len(name), 63)], "agent")
}
