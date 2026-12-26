package orgkey

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// errOtherOrg means that the row of an organization holds the key of another.
var errOtherOrg = errors.New("orgkey: stored key belongs to another organization")

var errRewrap = errors.New("orgkey: the renewed key does not open to the old one")

// load gets the key of orgID for a caller that did not find it in the cache. It
// goes on when ctx ends and the caller leaves, for waitLimit at most: the next
// caller finds the key in the cache.
func (k *Keys) load(ctx context.Context, orgID uuid.UUID, create bool) (*orgKey, error) {
	type result struct {
		key *orgKey
		err error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		r.err = k.alone(context.WithoutCancel(ctx), orgID, func(ctx context.Context) (err error) {
			r.key, err = k.fetch(ctx, orgID, create)
			return err
		})
		done <- r
	}()
	select {
	case r := <-done:
		return r.key, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// alone runs fn when no other work for orgID uses a connection, so that one
// organization never holds both. The wait and fn take waitLimit at most.
func (k *Keys) alone(ctx context.Context, orgID uuid.UUID, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, waitLimit)
	defer cancel()
	e := k.entry(orgID)
	select {
	case e.slot <- struct{}{}:
		defer func() { <-e.slot }()
		return fn(ctx)
	case <-ctx.Done():
		return fmt.Errorf("orgkey: wait: %w", ctx.Err())
	}
}

// fetch returns the key that the work before it left in the cache, or reads it
// and keeps it there. Every caller fetches for itself: one that wants a key
// created is not served by a read that found none, and one that asks after
// Forget not by a read from before. A key read while something was forgotten may
// be the forgotten one: its caller, who asked before, gets it, the cache does not.
func (k *Keys) fetch(ctx context.Context, orgID uuid.UUID, create bool) (*orgKey, error) {
	k.mu.RLock()
	e, forgets := k.entries[orgID], k.forgets
	key := e.key
	k.mu.RUnlock()
	if key != nil {
		return key, nil
	}
	key, err := k.read(ctx, orgID, create)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.forgets == forgets {
		e.key = key
	}
	return key, nil
}

// read reads the key of orgID in a transaction of its own. Without a stored key
// it is ErrNoKey, or with create the key made here or by another replica at the
// same moment: one of them is stored and both use it. What read returns is
// committed.
func (k *Keys) read(ctx context.Context, orgID uuid.UUID, create bool) (key *orgKey, err error) {
	created := false
	err = dbx.InOrg(ctx, k.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		wrapped, wrapKeyID, err := stored(ctx, tx, orgID, "")
		if create && errors.Is(err, ErrNoKey) {
			if created, err = k.insert(ctx, tx, orgID); err != nil {
				return err
			}
			wrapped, wrapKeyID, err = stored(ctx, tx, orgID, "")
		}
		if err != nil {
			return err
		}
		key, err = k.unwrap(orgID, wrapped, wrapKeyID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if created { // the only trace when it replaces a row that was lost
		slog.InfoContext(ctx, "organization key created", "org_id", orgID, "key_id", KeyIDPrefix+key.box.KeyID())
	}
	return key, nil
}

func stored(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, lock string) (wrapped []byte, wrapKeyID string, err error) {
	err = tx.QueryRow(ctx, "SELECT wrapped, wrap_key_id FROM org_key WHERE org_id = $1 "+lock, orgID).Scan(&wrapped, &wrapKeyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", ErrNoKey
	}
	if err != nil {
		return nil, "", fmt.Errorf("orgkey: read: %w", err)
	}
	return wrapped, wrapKeyID, nil
}

// insert stores a new random key unless orgID has one by now. It waits for
// another transaction that is storing one. An organization whose purge has begun
// gets none (orgstate.ErrPurging): a new key would outlive the destroyed one. The
// purge begins with the row FOR UPDATE, which waits for a key that is being stored.
func (k *Keys) insert(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (created bool, err error) {
	var purging bool
	err = tx.QueryRow(ctx, "SELECT purge_started_at IS NOT NULL FROM organization WHERE id = $1 FOR KEY SHARE", orgID).Scan(&purging)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, fmt.Errorf("orgkey: organization not found: %w", apperr.ErrNotFound)
	case err != nil:
		return false, fmt.Errorf("orgkey: lock organization: %w", err)
	case purging:
		return false, orgstate.ErrPurging
	}
	secret := make([]byte, keyLen)
	if _, err := rand.Read(secret); err != nil {
		return false, fmt.Errorf("orgkey: random: %w", err)
	}
	wrapped, wrapKeyID, err := k.wrap(orgID, secret)
	if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, $2, $3) ON CONFLICT (org_id) DO NOTHING",
		orgID, wrapped, wrapKeyID)
	if err != nil {
		return false, fmt.Errorf("orgkey: create: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// wrap seals orgID || secret with the current installation key. secretbox
// binds a value to nothing, so the organization stands inside: a row copied to
// another organization is not taken for its key.
func (k *Keys) wrap(orgID uuid.UUID, secret []byte) (wrapped []byte, wrapKeyID string, err error) {
	return k.box.Seal(append(orgID[:], secret...))
}

func (k *Keys) unwrap(orgID uuid.UUID, wrapped []byte, wrapKeyID string) (*orgKey, error) {
	plain, err := k.box.Open(wrapped, wrapKeyID)
	if err != nil {
		return nil, fmt.Errorf("orgkey: unwrap: %w", err)
	}
	secret, ok := bytes.CutPrefix(plain, orgID[:])
	if !ok {
		return nil, errOtherOrg
	}
	return newOrgKey(secret)
}

// Hold returns the Open of the key of orgID that the database of tx holds, and
// keeps that key from being deleted until tx ends. It is for a caller that
// replaces values: Seal and Open use other connections, which after a failover
// may reach another database for a while. An organization without a key there is
// ErrNoKey.
func (k *Keys) Hold(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (open func(ciphertext []byte, keyID string) ([]byte, error), err error) {
	wrapped, wrapKeyID, err := stored(ctx, tx, orgID, "FOR KEY SHARE")
	if err != nil {
		return nil, err
	}
	key, err := k.unwrap(orgID, wrapped, wrapKeyID)
	if err != nil {
		return nil, err
	}
	return func(ciphertext []byte, keyID string) ([]byte, error) {
		return key.box.Open(ciphertext, strings.TrimPrefix(keyID, KeyIDPrefix))
	}, nil
}

// Rewrap wraps the stored key of orgID with the current installation key when
// a previous one wraps it. The key itself, and what it sealed, stay as they
// are. changed is false when there was nothing to do, also without a key.
func (k *Keys) Rewrap(ctx context.Context, orgID uuid.UUID) (changed bool, err error) {
	err = k.alone(ctx, orgID, func(ctx context.Context) error {
		return dbx.InOrg(ctx, k.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
			changed, err = k.rewrap(ctx, tx, orgID)
			return err
		})
	})
	if err != nil {
		return false, fmt.Errorf("organization %s: %w", orgID, err)
	}
	return changed, nil
}

// rewrap replaces exactly the bytes it read: a row that changed since then is
// left alone.
func (k *Keys) rewrap(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (changed bool, err error) {
	wrapped, wrapKeyID, err := stored(ctx, tx, orgID, "")
	if errors.Is(err, ErrNoKey) || (err == nil && wrapKeyID == k.box.KeyID()) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	key, err := k.unwrap(orgID, wrapped, wrapKeyID)
	if err != nil {
		return false, err
	}
	renewed, renewedKeyID, err := k.wrap(orgID, key.secret)
	if err != nil {
		return false, err
	}
	check, err := k.unwrap(orgID, renewed, renewedKeyID)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(check.secret, key.secret) { // everything of the organization hangs on it
		return false, errRewrap
	}
	tag, err := tx.Exec(ctx, "UPDATE org_key SET wrapped = $1, wrap_key_id = $2 WHERE org_id = $3 AND wrapped = $4",
		renewed, renewedKeyID, orgID, wrapped)
	if err != nil {
		return false, fmt.Errorf("orgkey: rewrap: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}
