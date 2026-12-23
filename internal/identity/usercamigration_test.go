package identity

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/migrations"
)

// A user CA made before 00680 (in org_ssh_ca) signs user certificates from
// org_ca 'user' right after the migration, with the same key.
func TestUserCAAfterMigration(t *testing.T) {
	s := newCLIStand(t)
	ctx := context.Background()
	org := seedOrg(t, s.pool, "Acme")
	alice := seedUser(t, s.pool, org, "alice", principal.RoleMember)

	owner := dbtest.OwnerPool(t, s.pool) // below 00760 only the owner has rights on the tables
	sqlDB := stdlib.OpenDBFromPool(owner)
	t.Cleanup(func() { _ = sqlDB.Close() })
	pr, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)
	_, err = pr.DownTo(ctx, 679)
	require.NoError(t, err)
	pk, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	ct, keyID, err := s.svc.cfg.Box.Seal(priv.Seed())
	require.NoError(t, err)
	sshPub, err := ssh.NewPublicKey(pk)
	require.NoError(t, err)
	_, err = owner.Exec(ctx, "INSERT INTO org_ssh_ca (org_id, ciphertext, key_id, public_key) VALUES ($1, $2, $3, $4)",
		org, ct, keyID, authorizedLine(sshPub))
	require.NoError(t, err)
	_, err = pr.Up(ctx)
	require.NoError(t, err)

	p := s.asBearer(t, s.cliLogin(t, org, alice).AccessToken, principal.RoleMember)
	_, pub := newEd25519(t, "")
	cert, err := s.svc.IssueUserCert(ctx, p, pub)
	require.NoError(t, err)
	assert.Equal(t, sshPub.Marshal(), cert.SignatureKey.Marshal(), "the migrated key signs")
	keys, err := s.svc.UserCAPublicKeys(ctx, org)
	require.NoError(t, err)
	assert.Equal(t, []string{authorizedLine(sshPub)}, keys)
	var n int
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT count(*) FROM org_ca WHERE org_id = $1 AND purpose = 'user'", org).Scan(&n))
	assert.Equal(t, 1, n, "no second user CA")

	cas, err := s.svc.ListCAs(ctx, principal.Principal{OrgID: org, UserID: alice, Role: principal.RoleOwner, InstanceAdmin: true, OrgState: orgstate.Active})
	require.NoError(t, err)
	var purposes []string
	for _, ca := range cas {
		purposes = append(purposes, ca.Purpose)
	}
	assert.Equal(t, []string{CAPurposeUser, CAPurposeTarget, CAPurposeHost, CAPurposeOAuth}, purposes)
	assert.Equal(t, authorizedLine(sshPub), cas[0].PublicKey, "ListCAs shows the migrated user CA")
}
