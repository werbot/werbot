package audit_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
)

// TestFormats: every sink format is present and formats an event; only OCSF
// moves the hash chain; CEF and OCSF carry the Werbot version.
func TestFormats(t *testing.T) {
	n := export.Native{ID: uuid.New(), OrgID: uuid.New(), Category: "audit", Action: "member.invite",
		Time: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), Actor: export.NativeActor{Kind: "system"}}
	raw, err := json.Marshal(n)
	require.NoError(t, err)
	e := export.Event{ID: n.ID, OrgID: n.OrgID, Category: n.Category, Action: n.Action, Time: n.Time, Raw: raw}

	fs := audit.Formats("1.2.3")
	require.Len(t, fs, 3)
	for name, prefix := range map[string]string{"native": `{"id":"`, "cef": "CEF:0|Werbot|Werbot|1.2.3|", "ocsf": "{"} {
		chain := export.Chain{UID: "sink"}
		r, err := fs[name](e, &chain)
		require.NoError(t, err, name)
		assert.Equal(t, n.ID, r.ID, name)
		assert.True(t, strings.HasPrefix(string(r.Body), prefix), "%s: %s", name, r.Body)
		if name == "ocsf" {
			assert.Contains(t, string(r.Body), `"version":"1.2.3"`)
			assert.Len(t, chain.Prev, 32, "ocsf moves the chain")
			assert.Equal(t, n.ID, chain.PrevID)
		} else {
			assert.Nil(t, chain.Prev, "%s leaves the chain", name)
		}
	}
}
