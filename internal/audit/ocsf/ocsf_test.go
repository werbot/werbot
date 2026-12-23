package ocsf

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
)

var update = flag.Bool("update", false, "rewrite testdata/golden")

func TestOCSFMetadata(t *testing.T) {
	n := auditNative("resource.create")
	r, m := mapped(t, n)
	assert.Equal(t, map[string]any{
		"uid": n.ID.String(), "version": "1.9.0", "event_code": "resource.create", "tenant_uid": n.OrgID.String(),
		"logged_time": 1796119200000.0, "profiles": []any{"host"},
		"product": map[string]any{"name": "Werbot", "vendor_name": "Werbot", "version": "1.0.0"},
	}, m["metadata"])
	assert.EqualValues(t, 3, m["category_uid"])
	assert.EqualValues(t, 1796119200000, m["time"])
	assert.Equal(t, "entity_management", r.Class)
	assert.Equal(t, n.ID, r.ID)
	assert.Equal(t, n.OrgID, r.OrgID)
	assert.Equal(t, n.Category, r.Category)
	assert.Equal(t, n.Action, r.Action)
	assert.Equal(t, 1, r.Severity)
	assert.Equal(t, map[string]any{"ip": "10.0.0.1"}, m["src_endpoint"])
	assert.NotContains(t, m, "attestation_list", "no chain, no record_integrity")

	n.Actor, n.IP = export.NativeActor{Kind: "gateway"}, ""
	_, m = mapped(t, n)
	assert.Equal(t, map[string]any{"app_name": "werbot-gateway"}, m["actor"])
	assert.Equal(t, map[string]any{"name": "werbot"}, m["src_endpoint"])
}

// TestOCSFAgentActor: an agent run acts as its sponsor, invoked by the
// agent; a finding keeps its endpoints in its evidence (2004 has no src_endpoint).
func TestOCSFAgentActor(t *testing.T) {
	want := map[string]any{
		"user":       map[string]any{"uid": testUser.String(), "name": "alice", "email_addr": "alice@example.com"},
		"invoked_by": "agent:claude",
	}
	_, m := mapped(t, agentDeny("write"))
	assert.Equal(t, want, m["actor"])
	assert.Equal(t, testRun.String(), m["unmapped"].(map[string]any)["werbot"].(map[string]any)["agent_run_id"])

	r, m := mapped(t, agentDeny("secrets"))
	assert.Equal(t, want, m["actor"])
	assert.Equal(t, []any{map[string]any{"src_endpoint": map[string]any{"ip": "10.0.0.1"},
		"dst_endpoint": map[string]any{"uid": "01900000-0000-7000-8000-0000000000ee", "name": "db1"}}}, m["evidences"])
	assert.Equal(t, testRun.String(), m["unmapped"].(map[string]any)["werbot"].(map[string]any)["agent_run_id"])
	assert.Equal(t, "detection_finding", r.Class)
	assert.Equal(t, 4, r.Severity)
	assert.Equal(t, true, m["is_alert"])
	assert.EqualValues(t, 1, m["status_id"], "a finding is New")
}

// TestOCSFKeepsSupportRequest: the request of support access is in the data of every
// query event, that of a rename included, which adds its new path. The event itself
// stays as it was, for the other formats.
func TestOCSFKeepsSupportRequest(t *testing.T) {
	const request = "01900000-0000-7000-8000-0000000000ab"
	for text, want := range map[string]map[string]any{
		"open /a":         {"support_request_id": request},
		"rename /a -> /b": {"support_request_id": request, "new_path": "/b"},
	} {
		n := queryNative("file", "ssh", text)
		n.Data = map[string]any{"support_request_id": request}
		_, m := mapped(t, n)
		assert.Equal(t, want, m["unmapped"].(map[string]any)["werbot"].(map[string]any)["data"], text)
		assert.Len(t, n.Data, 1, text)
	}
}

func TestOCSFSecurityControl(t *testing.T) {
	n := auditNative("session.deny")
	n.Data = map[string]any{"policy_ids": []any{"p1", "p2"}}
	r, m := mapped(t, n)
	assert.EqualValues(t, 2, m["action_id"])
	assert.EqualValues(t, 2, m["disposition_id"])
	assert.EqualValues(t, 2, m["status_id"])
	assert.Equal(t, []any{map[string]any{"decision": "deny", "policy": map[string]any{"uid": "p1"}}}, m["authorizations"])
	assert.Equal(t, []any{"host", "security_control"}, m["metadata"].(map[string]any)["profiles"])
	assert.Equal(t, 3, r.Severity)

	_, m = mapped(t, queryNative("query", "postgres", "SELECT 1"))
	assert.EqualValues(t, 1, m["action_id"])
	assert.EqualValues(t, 1, m["disposition_id"])
	assert.EqualValues(t, 1, m["status_id"])
	assert.Equal(t, []any{map[string]any{"decision": "allow"}}, m["authorizations"])

	_, m = mapped(t, auditNative("auth.mfa.fail"))
	assert.EqualValues(t, 2, m["status_id"])
	assert.NotContains(t, m, "action_id", "no decision, no security_control")
}

// attested splits an attested record into the hashed event and its attestation.
func attested(t *testing.T, body []byte) ([]byte, map[string]any) {
	t.Helper()
	i := bytes.LastIndex(body, []byte(attestationKey))
	require.GreaterOrEqual(t, i, 0)
	var list []map[string]any
	require.NoError(t, json.Unmarshal(body[i+len(attestationKey):len(body)-1], &list))
	require.Len(t, list, 1)
	return append(bytes.Clone(body[:i]), '}'), list[0]
}

func TestOCSFChain(t *testing.T) {
	sink := uuid.NewString()
	chain := &export.Chain{UID: sink}
	prev, prevID := make([]byte, 32), uuid.Nil
	for i, n := range []export.Native{auditNative("auth.login"), agentDeny("egress"), queryNative("query", "postgres", "SELECT 1")} {
		n.ID = uuid.New()
		r, err := Map(n, chain, "1.0.0")
		require.NoError(t, err)
		require.True(t, json.Valid(r.Body))
		body, a := attested(t, r.Body)
		sum := sha256.Sum256(append(bytes.Clone(prev), body...))
		assert.Equal(t, map[string]any{"algorithm_id": 3.0, "encoding_id": 1.0, "value": hex.EncodeToString(sum[:])}, a["fingerprint"])
		assert.Equal(t, sink, a["chain_uid"])
		if i == 0 {
			assert.NotContains(t, a, "prev_event", "the first event has no prev_event")
		} else {
			assert.Equal(t, map[string]any{"uid": prevID.String(), "fingerprint": map[string]any{
				"algorithm_id": 3.0, "encoding_id": 1.0, "value": hex.EncodeToString(prev)}}, a["prev_event"])
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(r.Body, &m))
		assert.Contains(t, m["metadata"].(map[string]any)["profiles"], "record_integrity")
		assert.Equal(t, sum[:], chain.Prev)
		assert.Equal(t, n.ID, chain.PrevID)

		body[len(body)/2] ^= 1
		changed := sha256.Sum256(append(bytes.Clone(prev), body...))
		assert.NotEqual(t, a["fingerprint"].(map[string]any)["value"], hex.EncodeToString(changed[:]), "a changed byte breaks the chain")
		prev, prevID = sum[:], n.ID
	}
}

func TestOCSFGolden(t *testing.T) {
	names := map[string]bool{
		"auth.login": true, "session.deny": true, "session.deny-agent-secrets": true, "member.role_update": true,
		"team.create": true, "access.binding.create": true, "resource.create": true, "session.start-ssh": true,
		"session.start-tunnel": true, "session.start-tcp": true, "session.start-postgres": true, "query.query": true,
		"query.file-rename": true, "query.tool_call-write": true, "audit.test": true,
	}
	for _, c := range classCases() {
		if !names[c.name] {
			continue
		}
		delete(names, c.name)
		// A fresh chain per golden: adding or reordering a case changes no other file.
		chain := &export.Chain{UID: "01900000-0000-7000-8000-00000000ffff", Prev: bytes.Repeat([]byte{0x11}, 32),
			PrevID: uuid.MustParse("01900000-0000-7000-8000-0000000000ff")}
		r, err := Map(c.n, chain, "1.0.0")
		require.NoError(t, err)
		got, name := string(r.Body)+"\n", c.name+".json"
		if *update {
			require.NoError(t, os.WriteFile(filepath.Join("testdata", "golden", name), []byte(got), 0o600))
			continue
		}
		want, err := fs.ReadFile(os.DirFS("testdata/golden"), name)
		require.NoError(t, err)
		assert.Equal(t, string(want), got, c.name)
	}
	assert.Empty(t, names, "every golden case exists")
}

// BenchmarkOCSFMap: ≤ 20 µs/op (500 events ≤ 10 ms).
func BenchmarkOCSFMap(b *testing.B) {
	n := agentDeny("write")
	n.Data["policy_ids"] = []any{"p1"}
	chain := &export.Chain{UID: "sink"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Map(n, chain, "1.0.0"); err != nil {
			b.Fatal(err)
		}
	}
}
