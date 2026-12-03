package export

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCategoryOf(t *testing.T) {
	for _, c := range []struct {
		s          Stream
		name, want string
	}{
		{StreamAudit, "session.start", "sessions"},
		{StreamAudit, "recording.finish", "sessions"},
		{StreamAudit, "member.invite", "audit"},
		{StreamAudit, "sessions.x", "audit"},
		{StreamAudit, "session", "audit"},
		{StreamAudit, "tool_call", "audit"},
		{StreamQueries, "query", "queries"},
		{StreamQueries, "command", "queries"},
		{StreamQueries, "file", "queries"},
		{StreamQueries, "tool_call", "tool_calls"},
		{StreamQueries, "session.start", "queries"},
	} {
		assert.Equal(t, c.want, CategoryOf(c.s, c.name), "%s %s", c.s, c.name)
	}
}
