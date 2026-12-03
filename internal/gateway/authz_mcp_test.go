package gateway

import (
	"net/netip"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/werbot/werbot/internal/connector/mcp" // registers "mcp" with its call action
)

// toolPolicies permit everything and forbid by the tool and its arguments;
// an argument is read only under has (the args record is closed).
const toolPolicies = `
permit (principal, action, resource);
forbid (principal, action, resource) when { context.tool like "delete_*" };
forbid (principal, action, resource) when { context.args has amount && context.args.amount > 100 };`

func TestDecideToolContext(t *testing.T) {
	m := newIDs("u1", "gh")
	p := compileTest(t, m, toolPolicies, nil, res{"gh", "gh", "mcp"})
	r, ok := p.Resource("gh")
	require.True(t, ok)
	ip := netip.MustParseAddr("10.1.2.3")
	call := func(tool string, args cedar.RecordMap) AccessRequest {
		return AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: ip, Action: "mcp.call", Kind: KindStream,
			Command: tool, Classes: []string{"read"}, Tool: tool, Args: cedar.NewRecord(args)}
	}
	assert.False(t, p.Decide(call("delete_issue", nil)).Allow, "tool glob")
	assert.True(t, p.Decide(call("get_issue", nil)).Allow)
	assert.False(t, p.Decide(call("pay", cedar.RecordMap{"amount": cedar.Long(101)})).Allow)
	assert.True(t, p.Decide(call("pay", cedar.RecordMap{"amount": cedar.Long(5)})).Allow)

	d := p.Decide(call("pay", cedar.RecordMap{"amount": cedar.String("1000")}))
	assert.False(t, d.Allow, "an argument of another type is an evaluation error, which denies")
	assert.Contains(t, d.Reasons[len(d.Reasons)-1], "error:")

	d = p.Decide(AccessRequest{User: User{ID: m["u1"]}, Resource: r, IP: ip, Kind: KindStream, Port: 443})
	assert.True(t, d.Allow, "a connect evaluates the tool keys without error: %v", d.Reasons)
}

// Ruling G2: the session PDP passes the tool and its arguments through.
func TestSessionPDPCarriesTool(t *testing.T) {
	args := cedar.NewRecord(cedar.RecordMap{"id": cedar.Long(1)})
	s := sessionPDP{base: AccessRequest{Port: 443, Kind: KindStream}}
	got := s.with(AccessRequest{Action: "mcp.call", Command: "get_issue", Classes: []string{"read"}, Tool: "get_issue", Args: args})
	assert.Equal(t, "get_issue", got.Tool)
	assert.True(t, args.Equal(got.Args))
	assert.Equal(t, uint16(443), got.Port, "the base fields stay")
}
