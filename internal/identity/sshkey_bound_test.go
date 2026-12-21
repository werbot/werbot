package identity

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestBoundKeyStaysInOrganization: a key added in a session bound to Acme
// signs in to Acme only, however the person joins Other later; a rename
// keeps the limit, the key list shows it, except to a session bound to another
// organization, and the key is registered for everyone as before. A key added
// in another session signs in to both.
func TestBoundKeyStaysInOrganization(t *testing.T) {
	for name, enter := range map[string]func(t *testing.T, s accountStand, acme, other uuid.UUID, ctx context.Context){
		"provisioned by the verified domain": func(t *testing.T, s accountStand, _, other uuid.UUID, _ context.Context) {
			t.Helper()
			setEmailVerified(t, s.pool, userIDByLogin(t, s.pool, "alice")) // as a reset would: Acme's provider proves nothing
			verifyDomain(t, s.pool, other, "example.com")
			_, created, err := provision(t, s.svc, s.pool, other, ProvisionInput{Email: "alice@example.com"})
			require.NoError(t, err)
			require.False(t, created)
		},
		"invited, accepted in the bound session": func(t *testing.T, s accountStand, _, other uuid.UUID, ctx context.Context) {
			t.Helper()
			seedUser(t, s.pool, other, "bob", principal.RoleOwner)
			bob, _ := loginCtx(t, s.svc, "bob")
			_, err := s.svc.AcceptInvite(ctx, AcceptInput{Token: invite(bob, t, s.svc, s.q, "alice@example.com", principal.RoleMember)}, "test")
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newAccountStand(t)
			acme, other := seedOrg(t, s.pool, "Acme"), seedOrg(t, s.pool, "Other")
			alice := seedUser(t, s.pool, acme, "alice", principal.RoleMember)
			token := boundSession(t, s.svc, s.pool, acme, "alice@example.com")
			ctx := principal.With(t.Context(), sessionOf(t, s.svc, token))
			ownCtx := principal.With(t.Context(), sessionOf(t, s.svc, sessionIn(t, s.svc, s.pool, alice, acme)))
			add := func(ctx context.Context) SSHKey {
				t.Helper()
				line, _ := newEd25519(t, "")
				k, err := s.svc.AddSSHKey(ctx, "laptop", line)
				require.NoError(t, err)
				return k
			}
			bound, free := add(ctx), add(ownCtx)
			assert.Equal(t, &acme, bound.BoundOrgID)
			assert.Nil(t, free.BoundOrgID)
			_, err := s.svc.LookupSSHKey(t.Context(), other, bound.FingerprintSHA256)
			require.ErrorIs(t, err, apperr.ErrNotFound, "no member of Other yet")

			enter(t, s, acme, other, ctx)
			k, err := s.svc.UpdateSSHKey(ownCtx, bound.ID, "renamed")
			require.NoError(t, err)
			assert.Equal(t, &acme, k.BoundOrgID)
			for org, keys := range map[uuid.UUID]map[string]bool{
				acme:  {bound.FingerprintSHA256: true, free.FingerprintSHA256: true},
				other: {bound.FingerprintSHA256: false, free.FingerprintSHA256: true},
			} {
				for fingerprint, works := range keys {
					ref, err := s.svc.LookupSSHKey(t.Context(), org, fingerprint)
					if works {
						require.NoError(t, err)
						assert.Equal(t, alice, ref.UserID)
						continue
					}
					require.ErrorIs(t, err, apperr.ErrNotFound)
					assert.Equal(t, UserRef{}, ref)
				}
			}
			_, err = s.svc.AddSSHKey(ownCtx, "", bound.PublicKey)
			require.ErrorIs(t, err, apperr.ErrAlreadyExists, "one registration of a fingerprint")

			limits := func(token string) map[string]string {
				t.Helper()
				list, err := s.keys.ListSSHKeys(t.Context(), cookieReq(&werbotv1.ListSSHKeysRequest{}, token))
				require.NoError(t, err)
				out := map[string]string{}
				for _, k := range list.Msg.GetKeys() {
					out[k.GetId()] = k.GetBoundOrgId()
				}
				return out
			}
			all := map[string]string{bound.ID.String(): acme.String(), free.ID.String(): ""}
			assert.Equal(t, all, limits(token), "bound to Acme")
			assert.Equal(t, all, limits(sessionIn(t, s.svc, s.pool, alice, other)), "a free session in Other")
			foreign := sessionIn(t, s.svc, s.pool, alice, other)
			_, err = s.pool.Exec(t.Context(), "UPDATE user_session SET idp_bound = true WHERE token_hash = $1", hashSecret(foreign))
			require.NoError(t, err)
			assert.Equal(t, map[string]string{free.ID.String(): ""}, limits(foreign), "bound to Other")
		})
	}
}

// keyInsert is an insert into user_ssh_key; its group is the column list.
var keyInsert = regexp.MustCompile(`(?is)(?:insert|merge)\s+into\s+(?:public\.)?"?user_ssh_key\b"?(?:\s+as\s+\w+)?\s*(\([^)]*\))?`)

// openKeyInserts counts the inserts into user_ssh_key in src and those that
// do not name bound_org_id.
func openKeyInserts(src string) (all, open int) {
	for _, m := range keyInsert.FindAllStringSubmatch(src, -1) {
		all++
		if !strings.Contains(m[1], "bound_org_id") {
			open++
		}
	}
	return all, open
}

// TestSSHKeyStatements: NULL is the open value of user_ssh_key.bound_org_id,
// so every insert into the table outside the migrations and the tests names
// the column; and the only statement that signs a user in by a key is
// LookupSSHKeyUser, which applies it: a new query on the table is decided here,
// and no Go code but the test tenant has one.
func TestSSHKeyStatements(t *testing.T) {
	all, open := openKeyInserts(`INSERT INTO user_ssh_key (user_id, bound_org_id) VALUES (1, 2);
		insert into user_ssh_key
			(user_id, name) SELECT 1, 'bound_org_id'; INSERT INTO user_ssh_key SELECT 1;
		MERGE INTO user_ssh_key k USING x ON true WHEN NOT MATCHED THEN INSERT (user_id) VALUES (1)`)
	require.Equal(t, [2]int{4, 3}, [2]int{all, open}, "control: the scan finds every form of an insert")
	require.True(t, keyInGo(t, "package a\nconst q = `SELECT 1\nFROM\tuser_ssh_key k`"), "control: a statement")
	require.False(t, keyInGo(t, "package a\nconst n = 1 // user_ssh_key.name"), "control: a comment")

	inserts := 0
	var queries, goFiles []string
	for path, src := range sourceFiles(t) {
		all, open := openKeyInserts(src)
		inserts += all
		assert.Zero(t, open, "%s: an insert into user_ssh_key names bound_org_id", path)
		if strings.Contains(path, "/queries") {
			queries = append(queries, keyQueries(src)...)
		}
		if strings.HasSuffix(path, ".go") && keyInGo(t, src) {
			goFiles = append(goFiles, path)
		}
	}
	assert.GreaterOrEqual(t, inserts, 3, "control: CreateSSHKey, the test tenant, the dev data")
	assert.ElementsMatch(t, []string{"ListSSHKeys", "CreateSSHKey", "UpdateSSHKey", "DeleteSSHKey", "LookupSSHKeyUser"}, queries)
	assert.Equal(t, []string{"internal/platform/db/dbtest/tenant.go"}, goFiles)
}

// keyInGo reports whether a string of the Go source src names user_ssh_key.
func keyInGo(t *testing.T, src string) (found bool) {
	t.Helper()
	if !strings.Contains(src, "user_ssh_key") {
		return false
	}
	f, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	require.NoError(t, err)
	ast.Inspect(f, func(n ast.Node) bool {
		if l, ok := n.(*ast.BasicLit); ok && l.Kind == token.STRING && strings.Contains(l.Value, "user_ssh_key") {
			found = true
		}
		return !found
	})
	return found
}

// keyQueries are the names of the sqlc queries in src on user_ssh_key.
func keyQueries(src string) (names []string) {
	for _, q := range strings.Split(src, "-- name: ")[1:] {
		if name, body, _ := strings.Cut(q, " "); strings.Contains(sqlComment.ReplaceAllString(body, ""), "user_ssh_key") {
			names = append(names, name)
		}
	}
	return names
}

// sourceFiles are the Go, SQL and shell sources of the repository by path,
// without tests, migrations and the generated queries.
func sourceFiles(t *testing.T) map[string]string {
	t.Helper()
	root := os.DirFS(filepath.Join("..", ".."))
	files := map[string]string{}
	for _, dir := range []string{"cmd", "deploy", "fixtures", "internal", "pkg", "scripts", "test"} {
		require.NoError(t, fs.WalkDir(root, dir, func(path string, d fs.DirEntry, err error) error {
			source := slices.Contains([]string{".go", ".sql", ".sh"}, filepath.Ext(path))
			if err != nil || d.IsDir() || !source || strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/dbq/") {
				return err
			}
			src, err := fs.ReadFile(root, path)
			files[path] = string(src)
			return err
		}))
	}
	return files
}
