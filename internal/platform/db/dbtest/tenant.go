package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/principal"
)

// Tenant is an organization with one object of every kind of phases 1–4
// (contract §1.9); stages add fields. Name ("<name>-<8 hex>") is part of the
// names of its objects, so a test finds the tenant in a response by it.
type Tenant struct {
	ID   uuid.UUID
	Name string

	Owner, Admin, Member, Team, SSHKey uuid.UUID
	Agent, AgentRun, CLISession        uuid.UUID // the agent and the cli_session are Member's
	Pool, Instance, JoinToken          uuid.UUID // gateway, gateway_instance, gateway_join_token
	Resource, Binding, Credential      uuid.UUID
	Session                            uuid.UUID // with a recording
	AccessRequest, Grant               uuid.UUID // approval, access_grant
	ApprovalPolicy, Lock               uuid.UUID
	CommandRule, CustomPolicy, MFARule uuid.UUID
	Preset, PathRule, TerminalRule     uuid.UUID // resource_preset, path_rule, terminal_rule
	IDP, AuditSink, SecretStore        uuid.UUID // idp_oidc, audit_sink, secret_store
	Host, HostJoinToken                uuid.UUID // ssh_host, host_join_token
	AgentProfile, ToolCall             uuid.UUID // the Agent's cli_session (Member's), an agent_tool_call of AgentRun
	ClassRule, AuditEvent              uuid.UUID // command_class_rule, audit_event
	MFAFactor, MFAChallenge            uuid.UUID // Owner's webauthn_credential and step-up mfa_challenge
	Export                             uuid.UUID // a ready org_export that is two days old, without its object

	DomainID   uuid.UUID
	DomainName string // the verified org_domain "<8 hex>.example.test"
}

// IDs returns every non-zero id of tn, the organization's first.
func (tn Tenant) IDs() []uuid.UUID {
	var out []uuid.UUID
	v := reflect.ValueOf(tn)
	for i := range v.NumField() {
		if id, ok := v.Field(i).Interface().(uuid.UUID); ok && id != uuid.Nil {
			out = append(out, id)
		}
	}
	return out
}

// NewTenant inserts a Tenant named name in one transaction as werbot_system.
func NewTenant(t testing.TB, pool *pgxpool.Pool, name string) Tenant {
	t.Helper()
	tag := make([]byte, 4)
	_, _ = rand.Read(tag) // never fails (crypto/rand)
	tn := Tenant{Name: name + "-" + hex.EncodeToString(tag)}
	if err := asSystem(pool, func(tx pgx.Tx) error {
		b := &builder{tx: tx, name: tn.Name}
		b.people(&tn)
		b.infra(&tn)
		b.access(&tn)
		b.rules(&tn)
		b.mfa(&tn)
		return b.err
	}); err != nil {
		t.Fatalf("dbtest: tenant %s: %v", tn.Name, err)
	}
	return tn
}

// NewChildTenant is NewTenant for a child of the organization parentID.
func NewChildTenant(t testing.TB, pool *pgxpool.Pool, parentID uuid.UUID, name string) Tenant {
	t.Helper()
	tn := NewTenant(t, pool, name)
	if err := asSystem(pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), "UPDATE organization SET parent_id = $2 WHERE id = $1", tn.ID, parentID)
		return err
	}); err != nil {
		t.Fatalf("dbtest: tenant %s: child of %s: %v", tn.Name, parentID, err)
	}
	return tn
}

// builder runs the inserts of a Tenant; the first error stops the rest.
type builder struct {
	tx   pgx.Tx
	name string
	err  error
}

// id runs sql (… RETURNING id) into dst unless an earlier insert failed.
func (b *builder) id(dst *uuid.UUID, sql string, args ...any) {
	if b.err == nil {
		b.err = b.tx.QueryRow(context.Background(), sql, args...).Scan(dst)
	}
}

func (b *builder) user(dst *uuid.UUID, org uuid.UUID, role string) {
	h := strings.ReplaceAll(uuid.NewString(), "-", "")
	b.id(dst, `WITH u AS (INSERT INTO users (email, login, name, password_hash) VALUES ($1, $2, $3, 'x') RETURNING id),
		m AS (INSERT INTO membership (org_id, user_id, role) SELECT $4, id, $5 FROM u)
		SELECT id FROM u`, h+"@example.com", h, b.name, org, role)
}

// sshKey inserts a key of user named name, for all organizations when bound is nil.
func (b *builder) sshKey(dst *uuid.UUID, user uuid.UUID, name string, bound *uuid.UUID) {
	b.id(dst, `INSERT INTO user_ssh_key (user_id, name, public_key, fingerprint_sha256, bound_org_id)
		VALUES ($1, $2, 'ssh-ed25519 test', 'SHA256:' || $3::text, $4) RETURNING id`, user, name, uuid.NewString(), bound)
}

func (b *builder) people(tn *Tenant) {
	b.id(&tn.ID, `WITH o AS (INSERT INTO organization (name) VALUES ($1) RETURNING id),
		s AS (INSERT INTO org_setting (org_id) SELECT id FROM o)
		SELECT id FROM o`, b.name)
	tn.DomainName = b.name[len(b.name)-8:] + ".example.test"
	b.id(&tn.DomainID, `INSERT INTO org_domain (org_id, domain, token, verified_at, checked_at)
		VALUES ($1, $2, $3, now(), now()) RETURNING id`, tn.ID, tn.DomainName, (rand.Text() + rand.Text())[:43])
	b.user(&tn.Owner, tn.ID, principal.RoleOwner)
	b.user(&tn.Admin, tn.ID, principal.RoleAdmin)
	b.user(&tn.Member, tn.ID, principal.RoleMember)
	b.id(&tn.Team, `WITH t AS (INSERT INTO team (org_id, name) VALUES ($1, $2) RETURNING id),
		m AS (INSERT INTO team_member (team_id, org_id, user_id) SELECT id, $1, $3 FROM t)
		SELECT id FROM t`, tn.ID, b.name, tn.Member)
	b.sshKey(&tn.SSHKey, tn.Member, b.name, nil)
	b.id(&tn.Agent, "INSERT INTO agent (org_id, sponsor_user_id, name, created_by) VALUES ($1, $2, $3, $2) RETURNING id",
		tn.ID, tn.Member, b.name)
	b.id(&tn.AgentRun, `INSERT INTO agent_run (org_id, agent_id, sponsor_user_id, client, status, max_actions, max_concurrent, expires_at)
		VALUES ($1, $2, $3, 'test', 'running', 10, 1, now() + interval '1 hour') RETURNING id`, tn.ID, tn.Agent, tn.Member)
	b.id(&tn.CLISession, `INSERT INTO cli_session (org_id, user_id, client_id, hostname, refresh_hash, expires_at, absolute_expires_at, idp_bound)
		VALUES ($1, $2, 'werbot-cli', $3, $4, now() + interval '1 day', now() + interval '30 days', false) RETURNING id`,
		tn.ID, tn.Member, b.name, []byte(uuid.NewString()))
	b.id(&tn.AgentProfile, `INSERT INTO cli_session (org_id, user_id, client_id, hostname, refresh_hash, agent_id, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot-cli', $3, $4, $5, now() + interval '1 day', now() + interval '30 days') RETURNING id`,
		tn.ID, tn.Member, b.name, []byte(uuid.NewString()), tn.Agent)
	b.id(&tn.ToolCall, "INSERT INTO agent_tool_call (org_id, run_id, tool, status) VALUES ($1, $2, $3, 'running') RETURNING id",
		tn.ID, tn.AgentRun, b.name)
}

func (b *builder) infra(tn *Tenant) {
	b.id(&tn.Pool, `INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id)
		VALUES ($1, $2, '\x00', 'test') RETURNING id`, tn.ID, b.name)
	b.id(&tn.Instance, `INSERT INTO gateway_instance (gateway_id, org_id, hostname, cert_serial, cert_expires_at)
		VALUES ($1, $2, $3, $4, now() + interval '24 hours') RETURNING id`, tn.Pool, tn.ID, b.name, uuid.NewString())
	b.id(&tn.JoinToken, `INSERT INTO gateway_join_token (token_hash, org_id, gateway_id, max_uses, expires_at)
		VALUES ($1, $2, $3, 1, now() + interval '1 hour') RETURNING id`, []byte(uuid.NewString()), tn.ID, tn.Pool)
	b.id(&tn.Resource, `INSERT INTO resource (org_id, name, type, category, config, gateway_id)
		VALUES ($1, $2, 'ssh', 'servers', '{}', $3) RETURNING id`, tn.ID, b.name, tn.Pool)
	b.id(&tn.Binding, `INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by)
		VALUES ($1, 'user', $2, $3, $4) RETURNING id`, tn.ID, tn.Member, tn.Resource, tn.Owner)
	b.id(&tn.Credential, `INSERT INTO credential (org_id, resource_id, kind, slot) VALUES ($1, $2, 'ssh_ca', 'primary') RETURNING id`,
		tn.ID, tn.Resource)
	b.id(&tn.Session, `WITH s AS (INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind)
			VALUES ($1, $2, $3, $4, $5, '10.0.0.1', 'terminal') RETURNING id, org_id),
		r AS (INSERT INTO recording (session_id, org_id, store) SELECT id, org_id, 'fs' FROM s)
		SELECT id FROM s`, tn.ID, tn.Member, tn.Resource, tn.Pool, tn.Instance)
	b.id(&tn.SecretStore, `INSERT INTO secret_store (org_id, name, kind, address, auth_method, auth_config, pool_ids)
		VALUES ($1, $2, 'vault', 'https://vault.example', 'jwt', '{"role": "werbot"}', $3) RETURNING id`,
		tn.ID, b.name, []uuid.UUID{tn.Pool})
	b.id(&tn.Host, `INSERT INTO ssh_host (org_id, hostname, principals, host_key, host_key_fingerprint, cert_serial, cert_expires_at, ca_generation)
		VALUES ($1, $2, '{127.0.0.1}', 'ssh-ed25519 test', 'SHA256:' || $3::text, 1, now() + interval '1 day', 1) RETURNING id`,
		tn.ID, b.name, uuid.NewString())
	b.id(&tn.HostJoinToken, "INSERT INTO host_join_token (org_id, name, token_hash) VALUES ($1, $2, $3) RETURNING id",
		tn.ID, b.name, []byte(uuid.NewString()))
	b.id(&tn.Export, `INSERT INTO org_export (org_id, requested_by, status, store, enc_key, object_key, bytes, expires_at, created_at)
		VALUES ($1, $2, 'ready', 'fs', 'org:00000000', $3, 1, now() + interval '5 days', now() - interval '2 days') RETURNING id`,
		tn.ID, tn.Owner, tn.ID.String()+"/exports/export.tar.gz")
}

func (b *builder) access(tn *Tenant) {
	b.id(&tn.AccessRequest, `INSERT INTO approval (org_id, kind, requester_user_id, resource_id, status, expires_at)
		VALUES ($1, 'access', $2, $3, 'pending', now() + interval '1 hour') RETURNING id`, tn.ID, tn.Member, tn.Resource)
	b.id(&tn.Grant, `INSERT INTO access_grant (org_id, user_id, resource_id, expires_at)
		VALUES ($1, $2, $3, now() + interval '1 hour') RETURNING id`, tn.ID, tn.Member, tn.Resource)
	b.id(&tn.ApprovalPolicy, `INSERT INTO approval_policy (org_id, name, mode, resource_selector, requesters, approvers)
		VALUES ($1, $2, 'manual', '{}', '{}', '{}') RETURNING id`, tn.ID, b.name)
	b.id(&tn.Lock, "INSERT INTO lock (org_id, target_type, target_id, reason) VALUES ($1, 'user', $2, $3) RETURNING id",
		tn.ID, tn.Member, b.name)
	b.id(&tn.IDP, `INSERT INTO idp_oidc (org_id, name, issuer, client_id, client_secret_ciphertext, key_id)
		VALUES ($1, $2, 'https://idp.example.test', $2, '\x00', 'test') RETURNING id`, tn.ID, b.name)
	// Off: a running server tries every enabled sink every 5 s, and this one has no URL.
	b.id(&tn.AuditSink, `INSERT INTO audit_sink (org_id, name, kind, format, categories, enabled)
		VALUES ($1, $2, 'webhook', 'native', '{audit}', false) RETURNING id`, tn.ID, b.name)
	b.id(&tn.AuditEvent, `INSERT INTO audit_event (org_id, actor_user_id, actor_kind, action, target_type, target_id)
		VALUES ($1, $2, 'user', 'resource.update', 'resource', $3) RETURNING id`, tn.ID, tn.Member, tn.Resource.String())
}

func (b *builder) rules(tn *Tenant) {
	const sel = `$1, $2, '{}', '{}'`
	b.id(&tn.CommandRule, "INSERT INTO command_rule (org_id, name, subjects, resource_selector, classes, effect) VALUES ("+sel+
		", '{destructive}', 'deny') RETURNING id", tn.ID, b.name)
	b.id(&tn.CustomPolicy, "INSERT INTO custom_policy (org_id, name, cedar) VALUES ($1, $2, 'permit(principal, action, resource);') RETURNING id",
		tn.ID, b.name)
	b.id(&tn.MFARule, "INSERT INTO mfa_rule (org_id, name, subjects, resource_selector, max_age) VALUES ("+sel+
		", interval '5 minutes') RETURNING id", tn.ID, b.name)
	b.id(&tn.PathRule, "INSERT INTO path_rule (org_id, name, subjects, resource_selector, paths, access, effect) VALUES ("+sel+
		", '{/etc}', 'write', 'deny') RETURNING id", tn.ID, b.name)
	b.id(&tn.TerminalRule, "INSERT INTO terminal_rule (org_id, name, subjects, resource_selector, mode) VALUES ("+sel+
		", 'deny') RETURNING id", tn.ID, b.name)
	b.id(&tn.ClassRule, "INSERT INTO command_class_rule (org_id, pattern, classes) VALUES ($1, $2, '{read}') RETURNING id", tn.ID, b.name)
	b.id(&tn.Preset, `INSERT INTO resource_preset (org_id, name, base_type, display_name, default_ports, category)
		VALUES ($1, 'p' || $3::text, 'tcp', $2, '[]', 'databases') RETURNING id`, tn.ID, b.name, b.name[len(b.name)-8:])
}

func (b *builder) mfa(tn *Tenant) {
	b.id(&tn.MFAFactor, `INSERT INTO webauthn_credential (user_id, name, credential_id, public_key, aaguid)
		VALUES ($1, $2, $3, '\x00', '\x00') RETURNING id`, tn.Owner, b.name, []byte(uuid.NewString()))
	b.id(&tn.MFAChallenge, `INSERT INTO mfa_challenge (org_id, user_id, code, binding, strength, expires_at)
		VALUES ($1, $2, '000000', 'web', 'any', now() + interval '1 hour') RETURNING id`, tn.ID, tn.Owner)
}
