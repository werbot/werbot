package inventory_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/platform/sshca"
)

func (e gwEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	tag, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
	require.Positive(t, tag.RowsAffected())
}

func (e gwEnv) text(t *testing.T, sql string, args ...any) (s string) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), sql, args...).Scan(&s))
	return s
}

// stored is every pool of org as text, with the sealed host keys.
func (e gwEnv) stored(t *testing.T, org uuid.UUID) string {
	t.Helper()
	return e.text(t, "SELECT coalesce(string_agg(g::text, ' ' ORDER BY id), '') FROM gateway g WHERE org_id = $1", org)
}

// toInstallationKey seals the stored host key of pool id again with
// the installation key, as a server before the organization keys left it.
func (e gwEnv) toInstallationKey(t *testing.T, id uuid.UUID) {
	t.Helper()
	var org uuid.UUID
	var ct []byte
	var keyID string
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"SELECT org_id, host_key_ciphertext, host_key_key_id FROM gateway WHERE id = $1", id).Scan(&org, &ct, &keyID))
	plain, err := e.keys.Open(t.Context(), org, ct, keyID)
	require.NoError(t, err)
	ct, keyID, err = e.box.Seal(plain)
	require.NoError(t, err)
	e.exec(t, "UPDATE gateway SET host_key_ciphertext = $1, host_key_key_id = $2 WHERE id = $3", ct, keyID, id)
}

// loseKey takes the data key of org away; the returned func puts it back.
func (e gwEnv) loseKey(t *testing.T, org uuid.UUID) (restore func()) {
	t.Helper()
	var wrapped []byte
	var id string
	require.NoError(t, e.sys.QueryRow(t.Context(), "DELETE FROM org_key WHERE org_id = $1 RETURNING wrapped, wrap_key_id", org).Scan(&wrapped, &id))
	e.keys.ForgetAll()
	return func() {
		e.exec(t, "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, $2, $3)", org, wrapped, id)
	}
}

// poolIn creates a pool with an address in the organization of ctx.
func (e gwEnv) poolIn(ctx context.Context, t *testing.T, name string) uuid.UUID {
	t.Helper()
	g, err := e.gw.Create(ctx, name)
	require.NoError(t, err)
	_, err = e.gw.Update(ctx, g.ID, name+".example.com:22", "", nil)
	require.NoError(t, err)
	return g.ID
}

func (e gwEnv) tokenIn(ctx context.Context, t *testing.T, pool uuid.UUID) string {
	t.Helper()
	_, tok, _, err := e.gw.CreateJoinToken(ctx, pool, 0, 0)
	require.NoError(t, err)
	return tok
}

// listed is the host key line of each pool in List, by id.
func (e gwEnv) listed(ctx context.Context, t *testing.T) map[uuid.UUID]string {
	t.Helper()
	list, err := e.gw.List(ctx)
	require.NoError(t, err)
	out := map[uuid.UUID]string{}
	for _, g := range list {
		out[g.ID] = g.HostKey
	}
	return out
}

// endpoints is the host key line of each pool clients are told of, by id.
func (e gwEnv) endpoints(ctx context.Context, t *testing.T, org uuid.UUID) map[uuid.UUID]string {
	t.Helper()
	pools, err := e.gw.PoolEndpoints(ctx, org)
	require.NoError(t, err)
	out := map[uuid.UUID]string{}
	for id, g := range pools {
		assert.NotEmpty(t, g.SSHAddress)
		out[id] = g.HostKey
	}
	return out
}

// accessible is the answer of ListAccessibleResources to the caller of ctx.
func (e gwEnv) accessible(ctx context.Context) (*connect.Response[werbotv1.ListAccessibleResourcesResponse], error) {
	return inventory.NewHandler(e.svc, fakeCreds{}, fakeAccess{}, e.gw, &fakeRequestable{}).
		ListAccessibleResources(ctx, connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
}

// lineOf is the public half of an enrolled private host key.
func lineOf(t *testing.T, hostKeyPEM []byte) string {
	t.Helper()
	s, err := gossh.ParsePrivateKey(hostKeyPEM)
	require.NoError(t, err)
	return sshca.AuthorizedKey(s.PublicKey())
}

func logTo(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs, old := &bytes.Buffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return logs
}

// TestHostKeySealedWithOrgKey: a new pool, also the pool "local", has its host
// key sealed with the key of its organization. Enrollment, the list and the
// endpoints of clients give the same key for a pool of either kind.
func TestHostKeySealedWithOrgKey(t *testing.T) {
	e := gwSetup(t)
	ctxB, orgB := e.otherOrg(t)
	poolB := e.poolIn(ctxB, t, "edge")
	storedB := e.stored(t, orgB)
	keyID := func(id uuid.UUID) string {
		return e.text(t, "SELECT host_key_key_id FROM gateway WHERE id = $1", id)
	}

	pool := e.poolIn(e.ctx, t, "edge")
	_, err := e.gw.CreateSystemJoinToken(t.Context(), e.org)
	require.NoError(t, err)
	local := uuid.MustParse(e.text(t, "SELECT id::text FROM gateway WHERE org_id = $1 AND name = 'local'", e.org))
	assert.Regexp(t, "^org:[0-9a-f]{8}$", keyID(pool))
	assert.Equal(t, keyID(pool), keyID(local), "one key per organization")
	assert.NotEqual(t, keyID(pool), keyID(poolB))

	want := e.listed(e.ctx, t)
	require.Len(t, want, 2)
	for _, kind := range []string{"organization", "installation"} {
		if kind == "installation" {
			e.toInstallationKey(t, pool)
			require.Equal(t, e.box.KeyID(), keyID(pool))
		}
		assert.Equal(t, want, e.listed(e.ctx, t), kind)
		assert.Equal(t, want[pool], lineOf(t, e.enroll(t, e.token(t, pool, 0), "gw").HostKeyPEM), kind)
		e.exec(t, "UPDATE gateway SET ssh_address = 'local.example.com:22' WHERE id = $1", local)
		assert.Equal(t, want, e.endpoints(e.ctx, t, e.org), kind)
	}
	assert.Equal(t, storedB, e.stored(t, orgB))
	assert.Equal(t, e.listed(ctxB, t)[poolB], lineOf(t, e.enroll(t, e.tokenIn(ctxB, t, poolB), "gw-b").HostKeyPEM))
}

// TestHostKeyErrorKeepsKey: a pool whose host key cannot be opened enrolls no
// gateway and gets no other key; it stays in the list of its admins without a
// key. The clients of the organization get an error and no list, so that they
// keep what they pinned; it says no more than that a key cannot be read. The
// other pools of the organization enroll, and another organization goes on. With
// the data key back the pool serves its old key.
func TestHostKeyErrorKeepsKey(t *testing.T) {
	e := gwSetup(t)
	ctxB, orgB := e.otherOrg(t)
	poolB := e.poolIn(ctxB, t, "edge")
	tokB, storedB := e.tokenIn(ctxB, t, poolB), e.stored(t, orgB)
	pool, old := e.poolIn(e.ctx, t, "edge"), e.poolIn(e.ctx, t, "old")
	e.toInstallationKey(t, old)
	tok, tokOld := e.token(t, pool, 0), e.token(t, old, 0)
	want := e.listed(e.ctx, t)
	require.Equal(t, want[pool], lineOf(t, e.enroll(t, tok, "gw").HostKeyPEM), "positive control")
	_, err := e.accessible(e.ctx)
	require.NoError(t, err, "positive control")

	restore := e.loseKey(t, e.org)
	logs := logTo(t)
	stored := e.stored(t, e.org)
	_, err = e.gw.Enroll(t.Context(), enrollReq(tok, csr(t), "gw-2"))
	require.EqualError(t, err, "the key of a gateway cannot be read: failed precondition")
	assert.Equal(t, 1, e.uses(t, tok), "the token is not spent")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM gateway_instance WHERE gateway_id = $1", pool))
	assert.Equal(t, map[uuid.UUID]string{pool: "", old: want[old]}, e.listed(e.ctx, t))
	out, err := e.accessible(e.ctx)
	assert.Nil(t, out)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.EqualError(t, err, "failed_precondition: the key of a gateway cannot be read: failed precondition")
	_, err = e.accessible(ctxB)
	require.NoError(t, err)
	assert.Equal(t, want[old], lineOf(t, e.enroll(t, tokOld, "gw").HostKeyPEM))
	assert.Equal(t, stored, e.stored(t, e.org), "no key is replaced")
	assert.Equal(t, 0, e.count(t, "SELECT count(*) FROM org_key WHERE org_id = $1", e.org), "reading makes no key")
	assert.Equal(t, 1, strings.Count(logs.String(), "level=ERROR"), "both lists write one line for a pool: %s", logs)
	assert.Contains(t, logs.String(), "org_id="+e.org.String()+" gateway_id="+pool.String())
	assert.Contains(t, logs.String(), orgkey.ErrNoKey.Error())
	assert.NotContains(t, logs.String(), old.String())

	assert.Equal(t, e.listed(ctxB, t)[poolB], lineOf(t, e.enroll(t, tokB, "gw-b").HostKeyPEM), "B goes on")
	assert.Equal(t, storedB, e.stored(t, orgB))

	g, err := e.gw.Update(e.ctx, pool, "new.example.com:22", "", nil)
	require.NoError(t, err, "the address can be changed")
	assert.Equal(t, "new.example.com:22", g.SSHAddress)
	restore()
	assert.Equal(t, want, e.listed(e.ctx, t))
	assert.Equal(t, want, e.endpoints(e.ctx, t, e.org))
	assert.Equal(t, want[pool], lineOf(t, e.enroll(t, tok, "gw-2").HostKeyPEM))
}

// TestHostKeySealErrorCreatesNoPool: with a data key this server cannot unwrap
// no pool is made, neither with another key nor with a plain one, and no gateway
// enrolls. The caller is sent to the operator, whose log has the cause.
func TestHostKeySealErrorCreatesNoPool(t *testing.T) {
	e := gwSetup(t)
	ctxB, orgB := e.otherOrg(t)
	tok := e.token(t, e.poolIn(e.ctx, t, "first"), 0)
	e.enroll(t, tok, "gw") // positive control
	stored := e.stored(t, e.org)
	e.exec(t, "UPDATE org_key SET wrap_key_id = '00000000' WHERE org_id = $1", e.org)
	e.keys.ForgetAll()

	logs := logTo(t)
	text := "the encryption key of the organization cannot be read; ask the operator: failed precondition"
	_, err := e.gw.Create(e.ctx, "second")
	require.EqualError(t, err, text)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Contains(t, logs.String(), "org_id="+e.org.String()+" gateway=second err=")
	assert.Contains(t, logs.String(), secretbox.ErrUnknownKey.Error())
	_, err = e.gw.CreateSystemJoinToken(t.Context(), e.org)
	require.EqualError(t, err, text)
	_, err = e.gw.Enroll(t.Context(), enrollReq(tok, csr(t), "gw-2"))
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.Equal(t, 1, e.uses(t, tok))
	assert.Equal(t, stored, e.stored(t, e.org))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM gateway_join_token WHERE org_id = $1", e.org))

	e.poolIn(ctxB, t, "second")
	assert.Equal(t, 1, e.pools(t, orgB))
}
