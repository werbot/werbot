package dbtest

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NewFullTenant is NewTenant with a row in every other table that names an
// organization too (TestTenantFillsEveryTable). It is only for tests that count
// rows: the key, the bucket and the certificate authorities of the organization
// are placeholders, so nothing of it can be sealed, stored or signed.
func NewFullTenant(t testing.TB, pool *pgxpool.Pool, name string) Tenant {
	t.Helper()
	tn := NewTenant(t, pool, name)
	if err := asSystem(pool, func(tx pgx.Tx) error {
		b := &builder{tx: tx, name: tn.Name}
		b.settings(tn)
		b.signIns(tn)
		b.approvals(tn)
		b.resourceRows(tn)
		return b.err
	}); err != nil {
		t.Fatalf("dbtest: full tenant %s: %v", tn.Name, err)
	}
	return tn
}

// exec runs sql unless an earlier insert failed.
func (b *builder) exec(sql string, args ...any) {
	if b.err == nil {
		_, b.err = b.tx.Exec(context.Background(), sql, args...)
	}
}

func (b *builder) settings(tn Tenant) {
	b.exec("INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, 'x', 'x')", tn.ID)
	b.exec(`INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES ($1, 'users', 100, 'test')`, tn.ID)
	b.exec(`INSERT INTO org_storage (org_id, endpoint, bucket, access_key, secret_ciphertext, secret_key_id, verified_at)
		VALUES ($1, 'https://s3.example.test', 'bucket', 'x', 'x', 'org:00000000', now())`, tn.ID)
	b.exec("INSERT INTO org_ca (org_id, purpose, ciphertext, key_id, public_key) VALUES ($1, 'user', 'x', 'x', 'x')", tn.ID)
	b.exec("INSERT INTO workload_ca (org_id, cert_pem, ciphertext, key_id) VALUES ($1, 'x', 'x', 'x')", tn.ID)
	b.exec("INSERT INTO saml_idp_key (org_id, cert_pem, key_ciphertext, key_id) VALUES ($1, 'x', 'x', 'x')", tn.ID)
	b.exec("INSERT INTO gateway_tls_cert (gateway_id, org_id, cert_pem, key_ciphertext, key_id, not_after) VALUES ($1, $2, 'x', 'x', 'x', now())", tn.Pool, tn.ID)
	b.exec("INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, current_date, 'human', $2)", tn.ID, tn.Member)
}

func (b *builder) signIns(tn Tenant) {
	var session uuid.UUID
	b.id(&session, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 day') RETURNING id`, []byte(uuid.NewString()), tn.Member, tn.ID)
	b.exec(`INSERT INTO oauth_auth_request (client_id, redirect_uri, code_challenge, scopes, user_id, org_id, agent_id, approved_session, expires_at)
		VALUES ('werbot-cli', 'http://127.0.0.1/', 'x', '{}', $1, $2, $3, $4, now() + interval '1 hour')`, tn.Member, tn.ID, tn.Agent, session)
	b.exec(`INSERT INTO oauth_device_code (device_code_hash, user_code, client_id, scopes, user_id, org_id, approved_session, expires_at)
		VALUES ($1, $2, 'werbot-cli', '{}', $3, $4, $5, now() + interval '1 hour')`,
		[]byte(uuid.NewString()), uuid.NewString(), tn.Member, tn.ID, session)
	b.exec(`INSERT INTO one_time_token (token_hash, kind, org_id, email, role, expires_at)
		VALUES ($1, 'invite', $2, 'new@example.test', 'member', now() + interval '1 hour')`, []byte(uuid.NewString()), tn.ID)
	b.exec("INSERT INTO user_idp_link (user_id, idp_id, org_id, subject) VALUES ($1, $2, $3, 'x')", tn.Member, tn.IDP, tn.ID)
	b.exec("INSERT INTO mfa_verification (org_id, user_id, binding, method) VALUES ($1, $2, 'web', 'totp')", tn.ID, tn.Member)
	b.exec(`INSERT INTO webauthn_ceremony (org_id, user_id, kind, session_data, expires_at)
		VALUES ($1, $2, 'register', '{}', now() + interval '1 hour')`, tn.ID, tn.Member)
	b.exec(`INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, user_session_id, expires_at)
		VALUES ($1, $2, $3, $4, sha256(gen_random_uuid()::text::bytea), $5, now() + interval '1 hour')`, tn.ID, tn.Member, tn.Resource, tn.Pool, session)
	b.exec(`INSERT INTO app_login_code (code_hash, state_hash, org_id, user_id, resource_id, gateway_id, user_session_id, expires_at)
		VALUES (sha256(gen_random_uuid()::text::bytea), sha256('x'), $1, $2, $3, $4, $5, now() + interval '1 hour')`,
		tn.ID, tn.Member, tn.Resource, tn.Pool, session)
	var key uuid.UUID
	b.sshKey(&key, tn.Member, "bound", &tn.ID)
	b.exec(`INSERT INTO stream_ticket (org_id, mode, session_id, user_id, gateway_instance_id, target_server_id, user_session_id, expires_at)
		VALUES ($1, 'observe', $2, $3, $4, $4, $5, now() + interval '1 hour')`, tn.ID, tn.Session, tn.Member, tn.Instance, session)
}

func (b *builder) approvals(tn Tenant) {
	b.exec("INSERT INTO approval_approver (approval_id, org_id, step, user_id, source) VALUES ($1, $2, 0, $3, 'policy')",
		tn.AccessRequest, tn.ID, tn.Admin)
	b.exec("INSERT INTO approval_vote (approval_id, org_id, user_id, decision) VALUES ($1, $2, $3, 'approve')", tn.AccessRequest, tn.ID, tn.Admin)
	b.exec(`INSERT INTO approval_plan_step (approval_id, idx, org_id, resource_id, text, sha256, classes, decision)
		VALUES ($1, 0, $2, $3, 'x', sha256('x'), '{}', 'allow')`, tn.AccessRequest, tn.ID, tn.Resource)
	// The account of the person who asked is deleted, so the tenant has no other one.
	b.exec(`INSERT INTO support_access_request (org_id, requester_name, requester_email, reason, role, duration, status, started_at, expires_at)
		VALUES ($1, 'Support', '', 'A session does not start', 'admin', '1 hour', 'ended', now(), now())`, tn.ID)
	b.exec("UPDATE access_grant SET approval_id = $1 WHERE id = $2 AND org_id = $3", tn.AccessRequest, tn.Grant, tn.ID)
	b.exec("UPDATE session SET agent_run_id = $1, tool_call_id = $2 WHERE id = $3 AND org_id = $4", tn.AgentRun, tn.ToolCall, tn.Session, tn.ID)
}

func (b *builder) resourceRows(tn Tenant) {
	b.exec("UPDATE resource SET preset_id = $1 WHERE id = $2 AND org_id = $3", tn.Preset, tn.Resource, tn.ID)
	b.exec("INSERT INTO resource_label (resource_id, org_id, key, value) VALUES ($1, $2, 'env', 'test')", tn.Resource, tn.ID)
	b.exec("INSERT INTO resource_country_rule (org_id, resource_id, country, effect) VALUES ($1, $2, 'DE', 'allow')", tn.ID, tn.Resource)
	b.exec("INSERT INTO resource_network_rule (org_id, resource_id, cidr, effect) VALUES ($1, $2, '10.0.0.0/8', 'allow')", tn.ID, tn.Resource)
	b.exec("INSERT INTO resource_schedule (resource_id, org_id, weekday, hour) VALUES ($1, $2, 1, 9)", tn.Resource, tn.ID)
	b.exec("INSERT INTO resource_host_key (resource_id, org_id, key_type, public_key, fingerprint_sha256) VALUES ($1, $2, 'x', 'x', 'x')", tn.Resource, tn.ID)
	b.exec("INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, checked_at) VALUES ($1, $2, $3, true, now())",
		tn.Resource, tn.Instance, tn.ID)
	b.exec(`INSERT INTO oidc_app_client (org_id, resource_id, client_id, secret_ciphertext, key_id, redirect_uris)
		VALUES ($1, $2, $3, 'x', 'x', '{https://app.example.test/cb}')`, tn.ID, tn.Resource, uuid.NewString())
	b.exec("INSERT INTO mcp_tool_pin (org_id, resource_id, tool, hash, status) VALUES ($1, $2, 'x', sha256('x'), 'approved')", tn.ID, tn.Resource)
	b.exec(`INSERT INTO mcp_upstream_token (org_id, user_id, resource_id, client_id, issuer, access_ciphertext, key_id, expires_at)
		VALUES ($1, $2, $3, 'x', 'x', 'x', 'x', now())`, tn.ID, tn.Member, tn.Resource)
	b.exec("INSERT INTO query_event (org_id, session_id, t, kind, text) VALUES ($1, $2, now(), 'query', 'SELECT 1')", tn.ID, tn.Session)
}
