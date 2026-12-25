package orglife

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// coreSealed are the sealed values of organizations in the core. A new one is
// added here once every reader of it takes both kinds of keys (orgkey.Keys).
var coreSealed = []SealedColumn{
	{"audit_sink", []string{"secret_ciphertext"}, "key_id"},
	{"credential", []string{"ciphertext"}, "key_id"},
	{"gateway", []string{"host_key_ciphertext"}, "host_key_key_id"},
	{"gateway_tls_cert", []string{"key_ciphertext"}, "key_id"},
	{"idp_oidc", []string{"client_secret_ciphertext"}, "key_id"},
	{"mcp_upstream_token", []string{"access_ciphertext", "refresh_ciphertext"}, "key_id"},
	{"oidc_app_client", []string{"secret_ciphertext"}, "key_id"},
	{"org_ca", []string{"ciphertext"}, "key_id"},
	{"org_ca", []string{"next_ciphertext"}, "next_key_id"},
	{"org_setting", []string{"llm_api_key_ciphertext"}, "llm_key_id"},
	{"org_storage", []string{"secret_ciphertext"}, "secret_key_id"},
	{"saml_idp_key", []string{"key_ciphertext"}, "key_id"},
	{"saml_idp_key", []string{"next_key_ciphertext"}, "next_key_id"},
	{"secret_store", []string{"auth_secret_ciphertext"}, "key_id"},
	{"user_idp_link", []string{"refresh_ciphertext"}, "key_id"},
	{"workload_ca", []string{"ciphertext"}, "key_id"},
}

// notMoved are all other binary columns and key ids of the core, with the
// reason why the reseal has nothing to do there.
var notMoved = map[string]string{
	"app_login_code.code_hash":            "hash",
	"app_login_code.state_hash":           "hash",
	"app_session.token_hash":              "hash",
	"approval.command_sha256":             "hash",
	"approval_plan_step.sha256":           "hash",
	"audit_sink.chain_hash":               "hash",
	"cli_session.prev_refresh_hash":       "hash",
	"cli_session.refresh_hash":            "hash",
	"gateway_join_token.token_hash":       "hash",
	"host_join_token.token_hash":          "hash",
	"mcp_tool_pin.hash":                   "hash",
	"mfa_challenge.ssh_session_id":        "id of an SSH connection",
	"mfa_recovery_code.code_hash":         "hash",
	"oauth_auth_request.code_hash":        "hash",
	"oauth_device_code.device_code_hash":  "hash",
	"one_time_token.token_hash":           "hash",
	"recording.final_hash":                "hash",
	"recording.last_hash":                 "hash",
	"recording.manifest_signature":        "signature",
	"river_job.unique_key":                "hash",
	"session.output_sha256":               "hash",
	"user_session.token_hash":             "hash",
	"geoip_db.data":                       "public data",
	"host_renew_nonce.nonce":              "nonce",
	"license.payload":                     "signed, not secret",
	"license.signature":                   "signature",
	"signing_key.public_key":              "public key",
	"webauthn_credential.aaguid":          "public",
	"webauthn_credential.credential_id":   "public",
	"webauthn_credential.public_key":      "public key",
	"org_key.wrapped":                     "the key itself: orgkey.Keys.Rewrap",
	"org_key.wrap_key_id":                 "the key itself: orgkey.Keys.Rewrap",
	"installation.resealed_key_id":        "result of the reseal",
	"ca_key.ciphertext":                   "installation: CA of the gateway tunnel",
	"ca_key.key_id":                       "installation: CA of the gateway tunnel",
	"signing_key.ciphertext":              "installation: key of the recordings' manifests",
	"signing_key.key_id":                  "installation: key of the recordings' manifests",
	"oauth_signing_key.ciphertext":        "installation: OAuth key",
	"oauth_signing_key.key_id":            "installation: OAuth key",
	"oauth_signing_key.next_ciphertext":   "installation: OAuth key",
	"oauth_signing_key.next_key_id":       "installation: OAuth key",
	"oauth_signing_key.crypto_ciphertext": "installation: OAuth key",
	"oauth_signing_key.crypto_key_id":     "installation: OAuth key",
	"totp_secret.ciphertext":              "account: a person can be in several organizations",
	"totp_secret.key_id":                  "account: a person can be in several organizations",
}

func (r *rig) sealed(t *testing.T) (cols []SealedColumn, unclear error) {
	t.Helper()
	require.NoError(t, r.system(t, func(tx pgx.Tx) error {
		cols, unclear = SealedColumns(t.Context(), tx)
		return nil
	}))
	return cols, unclear
}

// TestSealedColumnsCatalog: the reseal covers exactly the sealed values of
// organizations, and every other column that could be one says why it is not.
func TestSealedColumnsCatalog(t *testing.T) {
	t.Parallel()
	pool, _ := dbtest.New(t)
	r := &rig{pool: pool, sys: dbtest.SystemPool(t, pool)}
	cols, err := r.sealed(t)
	require.NoError(t, err)
	assert.Equal(t, coreSealed, cols)

	known := map[string]bool{}
	for _, c := range cols {
		known[c.Table+"."+c.KeyID] = true
		for _, name := range c.Ciphertexts {
			known[c.Table+"."+name] = true
		}
	}
	rows, err := r.sys.Query(t.Context(), `SELECT c.relname || '.' || a.attname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND a.attnum > 0 AND NOT a.attisdropped
		AND (a.atttypid IN ('bytea'::regtype, 'bytea[]'::regtype) OR a.attname ~ '(ciphertext|key_id|sealed)')`)
	require.NoError(t, err)
	all, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, name := range all {
		seen[name] = true
		assert.True(t, known[name] != (notMoved[name] != ""), "%s: name it *ciphertext with a key id, or say here why it is no secret of an organization", name)
	}
	for name := range notMoved {
		assert.True(t, seen[name], "%s is gone: remove its line", name)
	}
}

// TestSealedColumnsUnclear: a table that does not show which key id belongs to
// which value, or whose rows may have no organization, is an error and is left
// out; the others are still found.
func TestSealedColumnsUnclear(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ columns, want string }{
		"no key id":       {"org_id uuid NOT NULL, x_ciphertext bytea", "orglife: no key column for extra.x_ciphertext"},
		"key id no text":  {"org_id uuid NOT NULL, x_ciphertext bytea, x_key_id uuid", "orglife: no key column for extra.x_ciphertext"},
		"another id":      {"org_id uuid NOT NULL, client_ciphertext bytea, client_id text", "orglife: no key column for extra.client_ciphertext"},
		"unused key id":   {"org_id uuid NOT NULL, x_ciphertext bytea, key_id text, y_key_id text", "orglife: no sealed column for extra.y_key_id"},
		"no organization": {"org_id uuid, x_ciphertext bytea, key_id text", "orglife: rows of extra may have no organization"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool, _ := dbtest.New(t)
			r := &rig{pool: pool}
			_, err := dbtest.OwnerPool(t, pool).Exec(t.Context(), "CREATE TABLE extra ("+c.columns+")")
			require.NoError(t, err)
			cols, err := r.sealed(t)
			require.NoError(t, err, "without the policy it is no table of organizations")
			require.Equal(t, coreSealed, cols)
			_, err = dbtest.OwnerPool(t, pool).Exec(t.Context(), "SELECT werbot_org_rls('extra')")
			require.NoError(t, err)
			cols, err = r.sealed(t)
			assert.EqualError(t, err, c.want)
			assert.Equal(t, coreSealed, cols)
		})
	}
	cols, err := pairKeys("t", []string{"a_ciphertext", "b_ciphertext", "ciphertext"}, []string{"a_id", "a_key_id", "key_id"})
	require.NoError(t, err)
	assert.Equal(t, []SealedColumn{{"t", []string{"a_ciphertext"}, "a_key_id"}, {"t", []string{"b_ciphertext", "ciphertext"}, "key_id"}}, cols)
}
