package ocsf

import (
	"encoding/csv"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
)

// qidMap is the QRadar QID map of the LEEF EventIDs.
const qidMap = "../../../deploy/qradar/werbot-qidmap.csv"

// eventID is the LEEF EventID of m.
func eventID(m mapping) string { return fmt.Sprintf("%d-%d", m.uid, m.activity) }

// reachable is the class name of every (class_uid, activity_id) classify can
// give, by LEEF EventID: the tables (session ones included), every branch of
// the conditional query mappings, the finding and the fallback.
func reachable() map[string]string {
	out := map[string]string{}
	add := func(m mapping) { out[eventID(m)] = m.name }
	for _, m := range exact {
		add(m)
	}
	for _, a := range slices.Concat(prefixes, suffixes) {
		add(a.m)
	}
	for _, action := range []string{"export.gap", "no.such.action"} {
		add(classify(&export.Native{Action: action}))
	}
	for _, ms := range slices.Concat(slices.Collect(maps.Values(sessionClasses)), []sessionMappings{networkSession}) {
		for _, m := range ms {
			add(m)
		}
	}
	query := func(kind, rt, text string, classes ...string) {
		add(queryMapping(&export.Native{Target: export.NativeTarget{ResourceType: rt}, Query: &export.NativeQuery{Kind: kind, Text: text, Classes: classes}}))
	}
	for op := range fileOps {
		query("file", "ssh", op+" /a")
	}
	for _, classes := range [][]string{{"write"}, {"read"}, nil, {"destructive"}} {
		query("file", "ssh", "open /a", classes...)
		query("tool_call", "mcp", "t", classes...)
	}
	query("file", "ssh", "stat /a")
	query("query", "postgres", "SELECT 1")
	return out
}

// TestQRadarQIDMapComplete: every (class_uid, activity_id) classify can give
// has exactly one row of the QID map and the map has no other row; each row
// names the class as its category, has a name, a severity 1–10 and a
// numeric low-level category.
func TestQRadarQIDMapComplete(t *testing.T) {
	want := reachable()
	for _, c := range classCases() {
		require.Contains(t, want, fmt.Sprintf("%d-%d", c.uid, c.activity), "the enumeration misses %s", c.name)
	}

	f, err := os.Open(qidMap)
	require.NoError(t, err)
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	assert.Equal(t, []string{"event_id", "event_category", "name", "severity", "low_level_category_id"}, rows[0])

	seen := map[string]bool{}
	for _, row := range rows[1:] {
		id := row[0]
		assert.False(t, seen[id], "duplicate row %s", id)
		seen[id] = true
		name, ok := want[id]
		if !assert.True(t, ok, "row %s is not a reachable pair", id) {
			continue
		}
		assert.Equal(t, name, row[1], id)
		assert.NotEmpty(t, row[2], id)
		sev, err := strconv.Atoi(row[3])
		assert.NoError(t, err, id)
		assert.True(t, sev >= 1 && sev <= 10, "severity of %s is %d", id, sev)
		_, err = strconv.Atoi(row[4])
		assert.NoError(t, err, id)
	}
	for id := range want {
		assert.True(t, seen[id], "no row for %s", id)
	}
}
