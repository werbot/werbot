package gateway

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// The denial of a site request goes to the audit with the keys of its query
// and without the values, as the querylog keeps it. Its approval has the full
// text, and the denial of any other type is the text as it was checked.
func TestSiteDenialHidesQueryValues(t *testing.T) {
	const text = "GET /a?token=rt-k2-secret"
	denial := func(typ string) string {
		p := &Pipeline{denials: newDenials(metrics.NewRegistry())}
		p.recordDenial(&Session{ID: uuid.New(), User: User{ID: uuid.New()}, Resource: Resource{Name: "r", Type: typ}})(ApprovalInput{Command: text})
		ds := p.denials.take()
		require.Len(t, ds, 1)
		return ds[0].GetTarget()
	}
	assert.Equal(t, "GET /a?token=***", denial("site"))
	assert.Equal(t, text, denial("elasticsearch"), "another type")
	assert.Equal(t, text, queryApproval(&Session{Resource: Resource{Type: "site"}}, ApprovalInput{Command: text}).Command, "the approval")
}
