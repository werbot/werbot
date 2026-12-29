package migrations_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// insertSlotCredential stores a password credential of resource in slot with username.
func insertSlotCredential(pool *pgxpool.Pool, f dbtest.Fixture, resource uuid.UUID, slot, username string) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO credential (org_id, resource_id, kind, ref, slot, username)
		VALUES ($1, $2, 'password', 'vault://main/kv/db#password', $3, $4)`, f.OrgID, resource, slot, username)
	return err
}

// TestMigrationCredentialSlotAdmin: 00620 adds the admin slot, which alone
// carries a login name; down deletes admin rows and restores the two-slot
// check without the username column.
func TestMigrationCredentialSlotAdmin(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	res := dbtest.Resource(t, pool, f.OrgID, "admin", nil)
	pr := provider22(t, owner)

	_, err := pr.DownTo(ctx, 601)
	require.NoError(t, err)
	p3Cred := constraintDefs(t, pool, "credential")
	_, err = pr.Up(ctx)
	require.NoError(t, err)

	require.NoError(t, insertSlotCredential(pool, f, res, "admin", "wb_admin"))
	require.NoError(t, insertSlotCredential(pool, f, res, "primary", ""))
	other := dbtest.Resource(t, pool, f.OrgID, "other", nil)
	violates(t, insertSlotCredential(pool, f, other, "admin", ""), "23514", "credential_username_check")
	violates(t, insertSlotCredential(pool, f, other, "primary", "wb_admin"), "23514", "credential_username_check")
	violates(t, insertSlotCredential(pool, f, other, "x", ""), "23514", "credential_slot_check")

	_, err = pr.DownTo(ctx, 601)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM credential WHERE slot = 'admin'`), "down deletes admin rows")
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM credential WHERE resource_id = '`+res.String()+`'`), "primary stays")
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'credential' AND column_name = 'username'`), "down drops username")
	assert.Equal(t, p3Cred, constraintDefs(t, pool, "credential"), "stage 34 checks under their names")
	_, err = pool.Exec(ctx, `INSERT INTO credential (org_id, resource_id, kind, ref, slot)
		VALUES ($1, $2, 'password', 'vault://main/kv/db#password', 'admin')`, f.OrgID, other)
	violates(t, err, "23514", "credential_slot_check")

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	require.NoError(t, insertSlotCredential(pool, f, other, "admin", "wb_admin"), "up again")
}

const tstz = "timestamp with time zone"

// stage39ReadableColumns are the core columns the stage-39 modules read
// (access reviews, compliance reports, policy simulation).
var stage39ReadableColumns = map[string]string{
	"membership.org_id": "uuid", "membership.user_id": "uuid", "membership.role": "text", "membership.created_at": tstz,
	"membership.disabled_at": tstz, "users.email": "text", "team.id": "uuid", "team.org_id": "uuid", "team.name": "text",
	"team_member.team_id": "uuid", "team_member.org_id": "uuid", "team_member.user_id": "uuid",
	"webauthn_credential.user_id": "uuid", "totp_secret.user_id": "uuid", "totp_secret.confirmed_at": tstz,
	"org_setting.org_id": "uuid", "org_setting.require_mfa": "text",
	"audit_event.org_id": "uuid", "audit_event.actor_user_id": "uuid", "audit_event.actor_kind": "text", "audit_event.action": "text",
	"audit_event.target_type": "text", "audit_event.target_id": "text", "audit_event.data": "jsonb", "audit_event.created_at": tstz,
	"session.client_ip": "inet", "session.command": "text", "session.classes": "ARRAY", "session.agent_run_id": "uuid",
	"user_session.org_id": "uuid", "user_session.user_id": "uuid", "user_session.last_seen_at": tstz,
	"agent.id": "uuid", "agent.org_id": "uuid", "agent.sponsor_user_id": "uuid", "agent.name": "text", "agent.status": "text",
	"agent_run.org_id": "uuid", "agent_run.sponsor_user_id": "uuid", "agent_run.started_at": tstz,
	"audit_sink.org_id": "uuid", "audit_sink.name": "text", "audit_sink.kind": "text", "audit_sink.enabled": "boolean",
	"audit_sink.categories": "ARRAY", "audit_sink.last_success_at": tstz, "audit_sink.failing_since": tstz,
	"approval.id": "uuid", "approval.org_id": "uuid", "approval.requester_user_id": "uuid", "approval.resource_id": "uuid",
	"approval.status": "text", "approval.decided_by": "uuid", "approval.decided_at": tstz, "approval.created_at": tstz,
	"approval_vote.approval_id": "uuid", "approval_vote.org_id": "uuid", "approval_vote.user_id": "uuid", "approval_vote.decision": "text",
	"access_grant.id": "uuid", "access_grant.org_id": "uuid", "access_grant.user_id": "uuid", "access_grant.resource_id": "uuid",
	"access_grant.approval_id": "uuid", "access_grant.created_at": tstz, "access_grant.expires_at": tstz, "access_grant.revoked_at": tstz,
	"access_grant.break_glass": "boolean", "access_grant.needs_review": "boolean",
	"access_binding.id": "uuid", "access_binding.org_id": "uuid", "access_binding.subject_type": "text",
	"access_binding.subject_id": "uuid", "access_binding.resource_id": "uuid", "access_binding.label_selector": "jsonb",
	"access_binding.created_at": tstz,
}

// TestModuleReadableSchema pins the core columns Enterprise modules read
// with their own SQL: renaming one or changing its type breaks them.
func TestModuleReadableSchema(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	want := map[string]string{
		"resource.id": "uuid", "resource.org_id": "uuid", "resource.name": "text", "resource.type": "text", "resource.gateway_id": "uuid",
		"session.id": "uuid", "session.org_id": "uuid", "session.resource_id": "uuid", "session.gateway_id": "uuid",
		"session.ended_at": "timestamp with time zone",
		"credential.id":    "uuid", "credential.org_id": "uuid", "credential.resource_id": "uuid", "credential.slot": "text",
		"credential.ref":      "text",
		"secret_store.org_id": "uuid", "secret_store.name": "text", "secret_store.kind": "text",
		// stage 36 (moderation): selectors and the moderated session
		"resource_label.resource_id": "uuid", "resource_label.org_id": "uuid", "resource_label.key": "text",
		"resource_label.value": "text", "session.user_id": "uuid", "session.kind": "text",
		"session.gateway_instance_id": "uuid", "session.started_at": "timestamp with time zone",
		"users.id": "uuid", "users.login": "text",
		// stage 47: background work leaves an organization that is not active
		"organization.id": "uuid", "organization.state": "text",
		// stage 48: the versions of the gateways of an organization
		"gateway_instance.org_id": "uuid", "gateway_instance.version": "text", "gateway_instance.last_seen_at": "timestamp with time zone",
		// stage 49: a letter about the plan is not written while the purge runs
		"organization.purge_started_at": "timestamp with time zone",
	}
	maps.Copy(want, stage39ReadableColumns)
	tables := map[string]bool{}
	for col := range want {
		tables[strings.SplitN(col, ".", 2)[0]] = true
	}
	rows, err := sys.Query(context.Background(), `SELECT table_name || '.' || column_name, data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = ANY($1)`, slices.Collect(maps.Keys(tables)))
	require.NoError(t, err)
	got := map[string]string{}
	for rows.Next() {
		var col, typ string
		require.NoError(t, rows.Scan(&col, &typ))
		if _, ok := want[col]; ok {
			got[col] = typ
		}
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, want, got)
}
