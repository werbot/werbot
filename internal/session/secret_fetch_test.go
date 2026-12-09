package session

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fetchAudit is one secret.fetch event.
type fetchAudit struct {
	actorKind, targetType, targetID string
	data                            map[string]any
}

// fetchAudits are the secret.fetch events of the organization by id.
func (e env) fetchAudits(t *testing.T) []fetchAudit {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT actor_kind, target_type, target_id, data FROM audit_event
		WHERE org_id = $1 AND action = 'secret.fetch' ORDER BY id`, e.org)
	require.NoError(t, err)
	defer rows.Close()
	var out []fetchAudit
	for rows.Next() {
		var a fetchAudit
		var raw []byte
		require.NoError(t, rows.Scan(&a.actorKind, &a.targetType, &a.targetID, &raw))
		require.NoError(t, json.Unmarshal(raw, &a.data))
		out = append(out, a)
	}
	require.NoError(t, rows.Err())
	return out
}

// TestEndSessionWritesSecretFetchOnce: the first close writes one
// secret.fetch per fetch with only store, mount, path, version, session_id
// and a refusal's error; a repeated close writes none.
func TestEndSessionWritesSecretFetchOnce(t *testing.T) {
	e := setup(t)
	id := e.open(t, &e.a, 0)
	r := &Result{SecretFetches: []SecretFetch{
		{Store: "main", Mount: "secret", Path: "app/db", Version: 3},
		{Store: "main", Mount: "secret", Path: "app/x", Error: "credential reference not found"},
	}}
	for range 2 {
		require.NoError(t, e.svc.End(bg, e.org, e.a, id, "closed", nil, r))
	}

	got := e.fetchAudits(t)
	require.Len(t, got, 2)
	for _, a := range got {
		assert.Equal(t, "gateway", a.actorKind)
		assert.Equal(t, "resource", a.targetType)
		assert.Equal(t, e.res.String(), a.targetID)
	}
	assert.Equal(t, map[string]any{"store": "main", "mount": "secret", "path": "app/db", "version": float64(3),
		"session_id": id.String()}, got[0].data)
	assert.Equal(t, map[string]any{"store": "main", "mount": "secret", "path": "app/x", "version": float64(0),
		"session_id": id.String(), "error": "credential reference not found"}, got[1].data)
}

// A session closed without fetches, and one closed by another path first,
// writes no secret.fetch.
func TestEndSessionSecretFetchNone(t *testing.T) {
	e := setup(t)
	require.NoError(t, e.svc.End(bg, e.org, e.a, e.open(t, &e.a, 0), "closed", nil, nil))
	closed := e.open(t, &e.a, 0)
	e.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", closed)
	require.NoError(t, e.svc.End(bg, e.org, e.a, closed, "closed", nil,
		&Result{SecretFetches: []SecretFetch{{Store: "main", Mount: "secret", Path: "a"}}}))
	assert.Empty(t, e.fetchAudits(t))
}

// TestEndSessionSecretFetchRefetch: a fetch of a non-vault reference audits
// store, path, its version_id and session_id, a refetch adds refetch true;
// mount and version are vault fields and stay out; a repeated close writes
// no duplicates.
func TestEndSessionSecretFetchRefetch(t *testing.T) {
	e := setup(t)
	id := e.open(t, &e.a, 0)
	r := &Result{SecretFetches: []SecretFetch{
		{Store: "main", Path: "db", VersionID: "AWSCURRENT"},
		{Store: "main", Path: "db", VersionID: "AWSPENDING", Refetch: true},
	}}
	for range 2 {
		require.NoError(t, e.svc.End(bg, e.org, e.a, id, "closed", nil, r))
	}
	got := e.fetchAudits(t)
	require.Len(t, got, 2)
	assert.Equal(t, map[string]any{"store": "main", "path": "db", "version_id": "AWSCURRENT", "session_id": id.String()}, got[0].data)
	assert.Equal(t, map[string]any{"store": "main", "path": "db", "version_id": "AWSPENDING", "refetch": true,
		"session_id": id.String()}, got[1].data)
}
