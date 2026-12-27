package identity

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity/oauth"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// sealedValue is one sealed column of a row.
type sealedValue struct {
	Row, KeyID string
	Ct         []byte
}

// sealedIn reads the values org stores in the columns ct and id of table.
func sealedIn(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, table, ct, id string) []sealedValue {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		"SELECT ctid::text, "+id+", "+ct+" FROM "+table+" WHERE org_id = $1 AND "+ct+" IS NOT NULL ORDER BY "+ct, org)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sealedValue])
	require.NoError(t, err)
	require.NotEmpty(t, out, "%s.%s", table, ct)
	return out
}

// toInstallationKey rewrites the values of org as v1.2.0 stored them.
func toInstallationKey(t *testing.T, svc *Service, pool *pgxpool.Pool, org uuid.UUID, table, ct, id string) {
	t.Helper()
	ctx := context.Background()
	for _, v := range sealedIn(t, pool, org, table, ct, id) {
		plain, err := svc.cfg.Keys.Open(ctx, org, v.Ct, v.KeyID)
		require.NoError(t, err)
		sealed, keyID, err := svc.cfg.Box.Seal(plain)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, "UPDATE "+table+" SET "+ct+" = $1, "+id+" = $2 WHERE org_id = $3 AND ctid = $4::tid", sealed, keyID, org, v.Row)
		require.NoError(t, err)
	}
}

// requireOrgKey checks that the values of org are sealed with its key, which
// other does not have.
func requireOrgKey(t *testing.T, svc *Service, pool *pgxpool.Pool, org, other uuid.UUID, table, ct, id string) {
	t.Helper()
	for _, v := range sealedIn(t, pool, org, table, ct, id) {
		require.True(t, strings.HasPrefix(v.KeyID, orgkey.KeyIDPrefix), "%s.%s: %s", table, ct, v.KeyID)
		_, err := svc.cfg.Keys.Open(context.Background(), org, v.Ct, v.KeyID)
		require.NoError(t, err)
		_, err = svc.cfg.Keys.Open(context.Background(), other, v.Ct, v.KeyID)
		require.ErrorIs(t, err, secretbox.ErrUnknownKey, "the key of another organization")
	}
}

// breakOrgKey makes the stored key of org one that no configured installation key opens.
func breakOrgKey(t *testing.T, svc *Service, pool *pgxpool.Pool, org uuid.UUID) {
	t.Helper()
	tag, err := pool.Exec(context.Background(), "UPDATE org_key SET wrap_key_id = 'deadbeef' WHERE org_id = $1", org)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	svc.cfg.Keys.ForgetAll()
}

// dropOrgKey removes the stored key of org.
func dropOrgKey(t *testing.T, svc *Service, pool *pgxpool.Pool, org uuid.UUID) {
	t.Helper()
	tag, err := pool.Exec(context.Background(), "DELETE FROM org_key WHERE org_id = $1", org)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	svc.cfg.Keys.ForgetAll()
}

func countOrgKeys(t *testing.T, pool *pgxpool.Pool) (n int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), "SELECT count(*) FROM org_key").Scan(&n))
	return n
}

// orgRow is the rows of org in table as text.
func orgRow(t *testing.T, pool *pgxpool.Pool, org uuid.UUID, table string) string {
	t.Helper()
	var row string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT coalesce(string_agg(x::text, E'\\n' ORDER BY x::text), '') FROM "+table+" x WHERE org_id = $1", org).Scan(&row))
	return row
}

// replica is another server on the database of svc: it has no signer in memory.
func replica(svc *Service) *Service { return New(svc.pool, svc.emails, svc.cfg) }

// requireInternal checks that err tells a caller nothing but an internal error.
func requireInternal(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.EqualError(t, apperr.ToConnect(err), "internal: internal error")
}

// New CA keys, the next ones of a rotation too, are sealed with the key of the
// organization; a server signs with them and with those v1.2.0 sealed.
func TestOrgCASealedWithOrgKey(t *testing.T) {
	for name, installation := range map[string]bool{"organization key": false, "installation key": true} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			ctx, a, b := t.Context(), dbtest.Seed(t, pool), dbtest.Seed(t, pool)
			owner := a.Principal(a.OwnerID)
			for _, f := range []dbtest.Fixture{a, b} {
				p := f.Principal(f.OwnerID)
				p.OrgState = orgstate.Active
				_, err := svc.ListCAs(ctx, p)
				require.NoError(t, err)
			}
			next, err := svc.StartRotation(ctx, owner, CAPurposeHost, "")
			require.NoError(t, err)
			requireOrgKey(t, svc, pool, a.OrgID, b.OrgID, "org_ca", "ciphertext", "key_id")
			requireOrgKey(t, svc, pool, a.OrgID, b.OrgID, "org_ca", "next_ciphertext", "next_key_id")
			rowsB := orgRow(t, pool, b.OrgID, "org_ca")
			if installation {
				toInstallationKey(t, svc, pool, a.OrgID, "org_ca", "ciphertext", "key_id")
				toInstallationKey(t, svc, pool, a.OrgID, "org_ca", "next_ciphertext", "next_key_id")
			}

			cert, gen, err := replica(svc).SignHostCert(ctx, a.OrgID, newHostKey(t), []string{"web-1"}, 1)
			require.NoError(t, err)
			assert.Equal(t, 2, gen)
			assert.Equal(t, next.NextPublicKey, authorizedLine(cert.SignatureKey), "the next key signs")
			_, err = svc.FinishRotation(ctx, owner, CAPurposeHost, true)
			require.NoError(t, err)
			cert, _, err = replica(svc).SignHostCert(ctx, a.OrgID, newHostKey(t), []string{"web-1"}, 2)
			require.NoError(t, err)
			assert.Equal(t, next.NextPublicKey, authorizedLine(cert.SignatureKey), "the finished rotation keeps its key")

			user, err := replica(svc).UserCA(ctx, a.OrgID)
			require.NoError(t, err)
			keys, err := svc.UserCAPublicKeys(ctx, a.OrgID)
			require.NoError(t, err)
			assert.Equal(t, keys, []string{authorizedLine(user.PublicKey())})
			assert.Equal(t, rowsB, orgRow(t, pool, b.OrgID, "org_ca"), "the other organization is unchanged")
		})
	}
}

// An organization whose key is lost or unreadable gets no signature and keeps
// its rows; the other one signs.
func TestOrgCAKeyErrorRefuses(t *testing.T) {
	for name, breakKey := range map[string]func(*testing.T, *Service, *pgxpool.Pool, uuid.UUID){
		"unreadable": breakOrgKey, "missing": dropOrgKey,
	} {
		t.Run(name, func(t *testing.T) {
			svc, pool, _ := newTestService(t)
			ctx, a, b := t.Context(), seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
			sign := func(org uuid.UUID) error {
				_, _, err := replica(svc).SignHostCert(ctx, org, newHostKey(t), []string{"web-1"}, 1)
				return err
			}
			require.NoError(t, sign(a))
			require.NoError(t, sign(b))
			breakKey(t, svc, pool, a)
			cas, key := orgRow(t, pool, a, "org_ca"), orgRow(t, pool, a, "org_key")

			requireInternal(t, sign(a))
			assert.Equal(t, cas, orgRow(t, pool, a, "org_ca"))
			assert.Equal(t, key, orgRow(t, pool, a, "org_key"))
			require.NoError(t, sign(b))
		})
	}
}

// A CA key and an LLM key that cannot be sealed are not stored, nor is the
// change they came with.
func TestSealErrorStoresNothing(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx, f := t.Context(), dbtest.Seed(t, pool)
	owner := f.Principal(f.OwnerID)
	in := OrgSettings{LLMBaseURL: "http://10.0.0.5/v1", LLMModel: "m", LLMAPIKey: testLLMKey}
	_, err := svc.UpdateSettings(ctx, owner, in, llmPaths)
	require.NoError(t, err)
	_, _, err = svc.CAKeys(ctx, f.OrgID)
	require.NoError(t, err)
	breakOrgKey(t, svc, pool, f.OrgID)
	state := func() string {
		return orgRow(t, pool, f.OrgID, "org_ca") + orgRow(t, pool, f.OrgID, "org_setting") +
			orgRow(t, pool, f.OrgID, "org_key") + orgRow(t, pool, f.OrgID, "audit_event")
	}
	before := state()

	in.LLMModel, in.LLMAPIKey = "other", "sk-other"
	_, err = svc.UpdateSettings(ctx, owner, in, llmPaths)
	requireInternal(t, err)
	_, err = svc.UserCA(ctx, f.OrgID)
	requireInternal(t, err)
	_, err = svc.StartRotation(ctx, owner, CAPurposeHost, "")
	requireInternal(t, err)
	assert.Equal(t, before, state())

	_, err = svc.UpdateSettings(ctx, owner, OrgSettings{}, []string{"llm_api_key"})
	require.NoError(t, err, "removing the key needs none")
}

// The LLM key is sealed with the key of the organization; one v1.2.0 sealed is read.
func TestLLMKeySealedWithOrgKey(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx, a, b := t.Context(), dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	for _, f := range []dbtest.Fixture{a, b} {
		_, err := svc.UpdateSettings(ctx, f.Principal(f.OwnerID),
			OrgSettings{LLMBaseURL: "http://10.0.0.5/v1", LLMModel: "m", LLMAPIKey: testLLMKey + f.OrgID.String()}, llmPaths)
		require.NoError(t, err)
	}
	requireOrgKey(t, svc, pool, a.OrgID, b.OrgID, "org_setting", "llm_api_key_ciphertext", "llm_key_id")
	opens := func(f dbtest.Fixture) {
		t.Helper()
		c, ok, err := svc.LLM(ctx, f.OrgID)
		require.NoError(t, err)
		if !ok || c.APIKey != testLLMKey+f.OrgID.String() {
			t.Error("LLM does not return the stored key")
		}
	}
	opens(a)
	rowB := orgRow(t, pool, b.OrgID, "org_setting")
	toInstallationKey(t, svc, pool, a.OrgID, "org_setting", "llm_api_key_ciphertext", "llm_key_id")
	opens(a)
	assert.Equal(t, rowB, orgRow(t, pool, b.OrgID, "org_setting"))

	breakOrgKey(t, svc, pool, b.OrgID)
	c, ok, err := svc.LLM(ctx, b.OrgID)
	requireInternal(t, err)
	assert.False(t, ok)
	assert.Empty(t, c.APIKey)
	opens(a)
}

// A second factor belongs to the account, which can be a member of several
// organizations, and the AS key to the installation: both keep the key of the
// installation and need none of an organization.
func TestTOTPStaysOnInstanceKey(t *testing.T) {
	svc, pool, p := newMFATest(t)
	ctx := t.Context()
	other := seedOrg(t, pool, "Other")
	_, err := pool.Exec(ctx, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", other, p.UserID)
	require.NoError(t, err)
	e, err := svc.EnrollTOTP(ctx, p)
	require.NoError(t, err)
	step := currentStep()
	require.NoError(t, svc.ConfirmTOTP(ctx, p, codeAt(t, e.Secret, step)))
	var keyID string
	require.NoError(t, pool.QueryRow(ctx, "SELECT key_id FROM totp_secret WHERE user_id = $1", p.UserID).Scan(&keyID))
	assert.Equal(t, svc.cfg.Box.KeyID(), keyID)

	require.NoError(t, oauth.EnsureSigningKey(ctx, svc.pool, svc.cfg.Box))
	admin := principal.Principal{UserID: seedUser(t, pool, p.OrgID, "root", principal.RoleOwner), OrgID: p.OrgID,
		Role: principal.RoleOwner, InstanceAdmin: true}
	setInstanceAdmin(t, pool, admin.UserID, true)
	_, err = svc.StartRotation(ctx, admin, CAPurposeOAuth, "")
	require.NoError(t, err)
	var ids []string
	require.NoError(t, pool.QueryRow(ctx, "SELECT ARRAY[key_id, crypto_key_id, next_key_id] FROM oauth_signing_key").Scan(&ids))
	assert.Equal(t, []string{keyID, keyID, keyID}, ids)
	assert.Zero(t, countOrgKeys(t, pool))

	_, _, err = svc.CAKeys(ctx, p.OrgID)
	require.NoError(t, err)
	breakOrgKey(t, svc, pool, p.OrgID)
	p.OrgID = other
	require.NoError(t, checkInTx(svc, p, codeAt(t, e.Secret, step+1)), "the factor works in the other organization")
}

// The setup, a new organization and a password login ask for no key; the first
// secret of the organization makes it.
func TestSetupMakesNoOrgKey(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := t.Context()
	token, err := svc.Setup(ctx, SetupInput{Email: "olga@example.com", Login: "olga", Name: "Olga", Password: testPassword,
		OrganizationName: "Acme"}, "test")
	require.NoError(t, err)
	p, err := svc.AuthenticateSession(ctx, token)
	require.NoError(t, err)
	var org uuid.UUID
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) {
		org, err = svc.CreateOrganization(ctx, tx, "Other", p.UserID)
		return err
	}))
	_, err = svc.Login(ctx, "olga@example.com", testPassword, "test")
	require.NoError(t, err)
	assert.Zero(t, countOrgKeys(t, pool))

	for _, id := range []uuid.UUID{p.OrgID, org} {
		_, _, err = svc.CAKeys(ctx, id)
		require.NoError(t, err)
	}
	assert.Equal(t, 2, countOrgKeys(t, pool))
}
