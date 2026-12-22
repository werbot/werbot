package credential_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// sealedTable is a table with the sealed columns cts under one key_id, where
// organizations a and b hold one row each.
type sealedTable struct {
	pool, sys *pgxpool.Pool
	box       *secretbox.Box // the installation keys
	a, b      uuid.UUID
	table     string
	cts       []string
	once      bool // write makes the row and never changes it
	write     func(svc *credential.Service, org uuid.UUID) error
	// read answers the plain text of the first column, "" when it only uses it
	read func(svc *credential.Service, org uuid.UUID) (string, error)
}

func (c sealedTable) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	tag, err := c.sys.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// row is the row of org in table as text, "" for none.
func (c sealedTable) row(t *testing.T, table string, org uuid.UUID) (row string) {
	t.Helper()
	require.NoError(t, c.sys.QueryRow(context.Background(),
		"SELECT coalesce(string_agg(t::text, ' '), '') FROM "+table+" t WHERE org_id = $1", org).Scan(&row))
	return row
}

func (c sealedTable) stored(t *testing.T, org uuid.UUID) (cts [][]byte, keyID string) {
	t.Helper()
	require.NoError(t, c.sys.QueryRow(context.Background(),
		"SELECT ARRAY["+strings.Join(c.cts, ", ")+"], key_id FROM "+c.table+" WHERE org_id = $1", org).Scan(&cts, &keyID))
	return cts, keyID
}

func (c sealedTable) store(t *testing.T, org uuid.UUID, cts [][]byte, keyID string) {
	t.Helper()
	c.exec(t, "UPDATE "+c.table+" SET key_id = $2 WHERE org_id = $1", org, keyID)
	for i, ct := range cts {
		c.exec(t, "UPDATE "+c.table+" SET "+c.cts[i]+" = $2 WHERE org_id = $1", org, ct)
	}
}

// opened are the plain values of org, opened by another server.
func (c sealedTable) opened(t *testing.T, org uuid.UUID) (plain [][]byte) {
	t.Helper()
	keys := orgKeys(t, c.pool, c.box)
	cts, keyID := c.stored(t, org)
	for _, ct := range cts {
		p, err := keys.Open(t.Context(), org, ct, keyID)
		require.NoError(t, err)
		plain = append(plain, p)
	}
	return plain
}

// legacy seals the values of org with the installation key, as v1.2.0 did.
func (c sealedTable) legacy(t *testing.T, org uuid.UUID) {
	t.Helper()
	cts := c.opened(t, org)
	for i, plain := range cts {
		var err error
		cts[i], _, err = c.box.Seal(plain)
		require.NoError(t, err)
	}
	c.store(t, org, cts, c.box.KeyID())
}

// reads requires that org reads the value it stored.
func (c sealedTable) reads(t *testing.T, svc *credential.Service, org uuid.UUID) {
	t.Helper()
	got, err := c.read(svc, org)
	require.NoError(t, err)
	if want := c.opened(t, org); got != "" {
		assert.Equal(t, string(want[0]), got)
	}
}

// refused requires an error with cause, a text for the client that names
// neither the cause nor a key, and no value.
func refused(t *testing.T, got string, err, cause error) {
	t.Helper()
	require.ErrorIs(t, err, cause)
	assert.Empty(t, got)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	text := apperr.ToConnect(err).Error()
	assert.Contains(t, text, "the secret cannot be ")
	for _, s := range []string{"orgkey", "secretbox", orgkey.KeyIDPrefix} {
		assert.NotContains(t, text, s)
	}
	assert.NotErrorIs(t, err, apperr.ErrNotFound, "callers take a missing credential for an empty one")
}

// check runs what holds for everything an organization seals.
func (c sealedTable) check(t *testing.T) {
	server := func(t *testing.T) *credential.Service { return newService(t, c.pool, c.box) } // a server with no key cached
	svc := server(t)
	require.NoError(t, c.write(svc, c.a))
	require.NoError(t, c.write(svc, c.b))
	ctA, keyA := c.stored(t, c.a)
	_, keyB := c.stored(t, c.b)
	assert.True(t, strings.HasPrefix(keyA, orgkey.KeyIDPrefix), "sealed with %q", keyA)
	assert.True(t, strings.HasPrefix(keyB, orgkey.KeyIDPrefix), "sealed with %q", keyB)
	assert.NotEqual(t, keyA, keyB)
	for _, s := range []*credential.Service{svc, server(t)} {
		c.reads(t, s, c.a)
		c.reads(t, s, c.b)
	}

	t.Run("installation key", func(t *testing.T) {
		c.legacy(t, c.a)
		_, keyID := c.stored(t, c.a)
		require.Equal(t, c.box.KeyID(), keyID)
		c.reads(t, server(t), c.a)
		if c.once {
			c.store(t, c.a, ctA, keyA)
			return
		}
		require.NoError(t, c.write(server(t), c.a))
		_, keyID = c.stored(t, c.a)
		assert.Equal(t, keyA, keyID, "a new value takes the key of the organization")
		c.reads(t, server(t), c.a)
	})
	t.Run("value of another organization", func(t *testing.T) {
		c.reads(t, server(t), c.b)
		ctA, _ := c.stored(t, c.a)
		ctB, _ := c.stored(t, c.b)
		c.store(t, c.b, ctA, keyA)
		before := c.row(t, c.table, c.b)
		got, err := c.read(server(t), c.b)
		refused(t, got, err, secretbox.ErrUnknownKey)
		assert.Equal(t, before, c.row(t, c.table, c.b))
		c.store(t, c.b, ctB, keyB)
		c.reads(t, server(t), c.b)
	})
	t.Run("no key", func(t *testing.T) {
		c.reads(t, server(t), c.a)
		before, ofB := c.row(t, c.table, c.a), c.row(t, "org_key", c.b)
		restore := c.takeKey(t, c.a)
		got, err := c.read(server(t), c.a)
		refused(t, got, err, orgkey.ErrNoKey)
		assert.Empty(t, c.row(t, "org_key", c.a), "a reader makes no key")
		assert.Equal(t, before, c.row(t, c.table, c.a))
		assert.Equal(t, ofB, c.row(t, "org_key", c.b))
		c.reads(t, server(t), c.b)
		restore()
		c.reads(t, server(t), c.a)
	})
	t.Run("unusable key", func(t *testing.T) {
		require.NoError(t, c.write(server(t), c.a))
		before, _ := c.stored(t, c.a)
		wrapped := c.row(t, "org_key", c.a)
		other := newService(t, c.pool, box(t, key(200))) // a server without the installation key
		got, err := c.read(other, c.a)
		refused(t, got, err, secretbox.ErrUnknownKey)
		if !c.once {
			refused(t, "", c.write(other, c.a), secretbox.ErrUnknownKey)
		}
		after, _ := c.stored(t, c.a)
		assert.Equal(t, before, after, "nothing is stored without the key")
		assert.Equal(t, wrapped, c.row(t, "org_key", c.a))
		c.reads(t, server(t), c.a)
		c.reads(t, server(t), c.b)
	})
}

// takeKey deletes the stored key of org and returns what puts it back.
func (c sealedTable) takeKey(t *testing.T, org uuid.UUID) (restore func()) {
	t.Helper()
	var wrapped []byte
	var keyID string
	require.NoError(t, c.sys.QueryRow(context.Background(),
		"DELETE FROM org_key WHERE org_id = $1 RETURNING wrapped, wrap_key_id", org).Scan(&wrapped, &keyID))
	return func() {
		t.Helper()
		c.exec(t, "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, $2, $3)", org, wrapped, keyID)
	}
}

// breakKey makes the stored key of org unreadable and returns what repairs it.
func (c sealedTable) breakKey(t *testing.T, org uuid.UUID) (repair func()) {
	t.Helper()
	var wrapped []byte
	require.NoError(t, c.sys.QueryRow(context.Background(), "SELECT wrapped FROM org_key WHERE org_id = $1", org).Scan(&wrapped))
	c.exec(t, "UPDATE org_key SET wrapped = 'broken' WHERE org_id = $1", org)
	return func() {
		t.Helper()
		c.exec(t, "UPDATE org_key SET wrapped = $2 WHERE org_id = $1", org, wrapped)
	}
}

// lockKeys makes the database stall on every stored key until unlock.
func lockKeys(t *testing.T, sys *pgxpool.Pool) (unlock func()) {
	t.Helper()
	tx, err := sys.Begin(context.Background())
	require.NoError(t, err)
	unlock = func() { _ = tx.Rollback(context.Background()) }
	t.Cleanup(unlock)
	_, err = tx.Exec(context.Background(), "LOCK TABLE org_key IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	return unlock
}
