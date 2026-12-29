package migrations_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// keysWithoutOrg are the foreign keys between two organization tables that do not carry
// org_id, each with what keeps both rows in one organization. Every other key carries it.
var keysWithoutOrg = map[string]string{
	"access_grant.approval_id -> approval":                    "access.grant: the approval is stored or decided (DecideApproval, by org_id) in the same transaction, the grant takes its organization",
	"approval.policy_id -> approval_policy":                   "access.loadEvaluator: chosen from the policies of the organization (ListApprovalPolicies), read in the same transaction",
	"resource_health.gateway_instance_id -> gateway_instance": "UpsertResourceHealth joins the instance by org_id",
	"session.gateway_id -> gateway":                           "tunnel.sessionStartOf: from the instance row of the verified certificate, as the organization is",
	"session.gateway_instance_id -> gateway_instance":         "tunnel.sessionStartOf: from the instance row of the verified certificate, as the organization is",
	"session.resource_id -> resource":                         "tunnel.ownResource refuses a resource outside the organization and pool of the gateway, before every start",
	"session.parent_id -> session":                            "session.Start.admit: OpenParentSession locks the parent by org_id, instance, user and resource in the same transaction",
	"stream_ticket.user_session_id -> user_session":           "session.insertTicket: the cookie session of the caller, whose organization the ticket gets",
	"app_login_code.user_session_id -> user_session":          "session.issueAppCode: the cookie session of the caller, whose organization the code gets",
	"app_session.user_session_id -> user_session":             "RedeemAppLoginCode takes it from a code of the organization, InsertIssuedAppSession joins it by org_id",
	"app_session.cli_session_id -> cli_session":               "InsertAppTokenSession and InsertIssuedAppSession join it by org_id",
	"oauth_auth_request.approved_session -> user_session":     "oauth.requireCookie: the cookie session that approves, whose organization the request gets (an application's: mayOpen refuses another one)",
	"oauth_device_code.approved_session -> user_session":      "oauth.requireCookie: the cookie session that approves, whose organization the code gets",
}

// TestCompositeOrgForeignKeys: a foreign key between two tables with an org_id carries
// org_id on both sides, or stands in keysWithoutOrg; an entry there without a key fails too.
func TestCompositeOrgForeignKeys(t *testing.T) {
	d := newRLSDB(t)
	require.NoError(t, pgx.BeginFunc(t.Context(), d.owner, func(tx pgx.Tx) error {
		known := dbtest.KeysWithoutOrg(t, tx)
		assert.ElementsMatch(t, slices.Collect(maps.Keys(keysWithoutOrg)), known)

		// The check itself: a key with org_id passes; one without it and one
		// with org_id at another position are reported.
		_, err := tx.Exec(t.Context(), `CREATE TABLE key_new (org_id uuid, good uuid, bare uuid, crossed uuid,
			FOREIGN KEY (good, org_id) REFERENCES gateway (id, org_id),
			FOREIGN KEY (bare) REFERENCES gateway (id),
			FOREIGN KEY (org_id, crossed) REFERENCES gateway (id, org_id))`)
		require.NoError(t, err)
		assert.ElementsMatch(t, append(known, "key_new.bare -> gateway", "key_new.org_id,crossed -> gateway"), dbtest.KeysWithoutOrg(t, tx))
		return nil
	}))
}
