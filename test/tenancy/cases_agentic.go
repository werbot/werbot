package tenancy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// Agents, agent profiles, user certificates and MCP upstreams. The methods
// of an agent run token run with the token of A's run (its sponsor is A's
// member); their requests name B's tool call or B's resource.
func init() {
	autos("AgentService", "DeleteAgent", "EndRun", "GetRun", "ListAgents", "ListRuns", "UpdateAgent")
	agent("CreateAgent", spec{tmpl: randomName})
	agent("ResumeRun", spec{seed: pausedRun})
	agent("RecordToolCall", spec{as: asRun, seed: unlocked, tmpl: fixed(`{"tool": "echo"}`)})
	agent("FinishToolCall", spec{as: asRun, seed: unlocked, tmpl: fixed(`{"status": "ok"}`)})
	agent("ListProxyTools", spec{as: asRun, seed: func(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
		unlocked(t, e, tn, isB)
		return mcpResource(t, e, tn, isB)
	}})
	agent("ProposePlan", spec{as: asRun, seed: planResource, tmpl: func(_ testing.TB, _ Env, tn werbottest.Tenant) string {
		return `{"steps": [{"resource": "` + planName(tn) + `", "text": "id"}]}`
	}})

	// A profile is opened by its agent's sponsor, A's member.
	autos("AgentProfileService", "ListAgentProfiles", "RevokeAgentProfile")
	Case("/werbot.v1.AgentProfileService/CreateAgentProfile", spec{as: asMember}.run)

	// The request holds only a public key: the certificate names A.
	Case("/werbot.v1.CertService/IssueUserCert", spec{as: asCLI, answer: certOfA,
		tmpl: func(t testing.TB, _ Env, _ werbottest.Tenant) string {
			return `{"publicKey": "` + newPublicKey(t) + `"}`
		}}.run)

	mcpTool("ListPins", spec{seed: toolPin})
	mcpTool("ApprovePin", spec{seed: toolPin, tmpl: fixed(`{"tool": "echo", "hash": "` + hex.EncodeToString(pinHash[:]) + `"}`)})
	mcpTool("BlockPin", spec{seed: toolPin, tmpl: fixed(`{"tool": "echo"}`)})

	for _, m := range []string{"Connect", "Disconnect", "ListConnections"} {
		Case("/werbot.v1.MCPUpstreamService/"+m, spec{seed: mcpResource}.run)
	}
}

func agent(method string, s spec)   { Case("/werbot.v1.AgentService/"+method, s.run) }
func mcpTool(method string, s spec) { Case("/werbot.v1.MCPToolService/"+method, s.run) }

// asRun is the agent token of A's run.
func asRun(t testing.TB, e Env) *http.Client { return e.Srv.BearerAs(t, e.A, e.A.Member, e.A.AgentRun) }

// asCLI is a CLI token of A's member.
func asCLI(t testing.TB, e Env) *http.Client { return e.Srv.BearerAs(t, e.A, e.A.Member, uuid.Nil) }

// unlocked deletes A's lock: the fixture locks A's member, the sponsor of
// A's run, and a locked agent is refused before its call.
func unlocked(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
	t.Helper()
	if !isB {
		_, err := e.Srv.Pool.Exec(t.Context(), "DELETE FROM lock WHERE id = $1", tn.Lock)
		require.NoError(t, err)
	}
	return nil
}

// planName is the name of tn's resource of planResource: not tn's name, as
// the answer to an unknown name quotes it.
func planName(tn werbottest.Tenant) string { return "plan-" + hex.EncodeToString(tn.ID[10:]) }

// planResource unlocks A's run and stores a resource of tn named planName
// that tn's member may use; its id (under a key no field reads) joins B's
// trace.
func planResource(t testing.TB, e Env, tn werbottest.Tenant, isB bool) map[string]uuid.UUID {
	t.Helper()
	unlocked(t, e, tn, isB)
	var id uuid.UUID
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), `WITH r AS (INSERT INTO resource (org_id, name, type, category, config, gateway_id)
			VALUES ($1, $2, 'ssh', 'servers', '{}', $3) RETURNING id),
		b AS (INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by) SELECT $1, 'user', $4, id, $5 FROM r)
		SELECT id FROM r`, tn.ID, planName(tn), tn.Pool, tn.Member, tn.Owner).Scan(&id))
	return map[string]uuid.UUID{"AgentService.ProposePlan.plan_resource": id}
}

// pausedRun pauses tn's run: a resume of B's would succeed but for its org.
func pausedRun(t testing.TB, e Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
	t.Helper()
	_, err := e.Srv.Pool.Exec(t.Context(), "UPDATE agent_run SET status = 'paused' WHERE id = $1", tn.AgentRun)
	require.NoError(t, err)
	return nil
}

// pinHash is the hash of the tool pin toolPin stores.
var pinHash = sha256.Sum256([]byte("tenancy"))

// toolPin stores a blocked pin of tool "echo" on tn's resource, described
// by tn's name (a list of B's pins would show it).
func toolPin(t testing.TB, e Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
	t.Helper()
	_, err := e.Srv.Pool.Exec(t.Context(), `INSERT INTO mcp_tool_pin (org_id, resource_id, tool, hash, description, status)
		VALUES ($1, $2, 'echo', $3, $4, 'blocked') ON CONFLICT DO NOTHING`, tn.ID, tn.Resource, pinHash[:], tn.Name)
	require.NoError(t, err)
	return nil
}

// mcpResource stores an oauth mcp resource of tn named after tn whose
// endpoint is a closed loopback port, with an approved pin and an upstream
// token of tn's owner (Disconnect deletes it), and binds tn's member to it.
func mcpResource(t testing.TB, e Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, e.Srv.Pool.QueryRow(t.Context(), `WITH r AS (INSERT INTO resource (org_id, name, type, category, config, gateway_id)
			VALUES ($1, $2, 'mcp', 'applications', '{"url": "https://127.0.0.1:1/mcp", "authMode": "oauth"}', $3) RETURNING id),
		b AS (INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by)
			SELECT $1, 'user', $4, id, $5 FROM r),
		p AS (INSERT INTO mcp_tool_pin (org_id, resource_id, tool, hash, description, status)
			SELECT $1, id, 'echo', $6, $2, 'approved' FROM r),
		k AS (INSERT INTO mcp_upstream_token (org_id, user_id, resource_id, client_id, issuer, access_ciphertext, key_id, expires_at)
			SELECT $1, $5, id, 'tenancy', 'https://127.0.0.1:1', '\x00', 'test', now() + interval '1 hour' FROM r)
		SELECT id FROM r`, tn.ID, tn.Name+"-mcp-"+uuid.NewString()[:8], tn.Pool, tn.Member, tn.Owner, pinHash[:]).Scan(&id))
	return map[string]uuid.UUID{"resource_id": id}
}

// certOfA: the certificate names A's organization, member and no B.
func certOfA(t testing.TB, e Env, body string) {
	t.Helper()
	var res struct{ Certificate string }
	require.NoError(t, json.Unmarshal([]byte(body), &res))
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(res.Certificate))
	require.NoError(t, err)
	cert, ok := key.(*ssh.Certificate)
	require.True(t, ok, "a certificate")
	id, err := sshca.Parse(cert)
	require.NoError(t, err)
	assert.Equal(t, e.A.ID, id.OrgID)
	assert.Equal(t, e.A.Member, id.UserID)
}
