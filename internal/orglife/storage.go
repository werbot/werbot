package orglife

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rate"
)

// errNoStorage means that the organization has no own bucket.
var errNoStorage = fmt.Errorf("the organization has no own recording bucket: %w", apperr.ErrUnavailable)

// settingsWait bounds one read of the settings, the wait for a connection
// included.
const settingsWait = 5 * time.Second

// StorageChecks is how many checks of its bucket an organization can make an hour:
// each one sends requests from the server to an address that the owner chooses.
const StorageChecks = 30

// StorageSettings is the own bucket of an organization, without its secret.
type StorageSettings struct {
	Endpoint, Bucket, Prefix, Region, AccessKey string
	VerifiedAt, UpdatedAt                       time.Time
}

// place is recording.store of the recordings in this bucket. It names what
// decides where the objects lie, and stays the same for ever: recordings carry it.
// The zero byte after each part keeps "ab"+"c" and "a"+"bc" apart.
func (s StorageSettings) place() string {
	sum := sha256.Sum256([]byte(s.Endpoint + "\x00" + s.Bucket + "\x00" + s.Prefix + "\x00"))
	return kindOwn + hex.EncodeToString(sum[:16])
}

// storageRow is a row of org_storage.
type storageRow struct {
	StorageSettings
	secret []byte
	keyID  string
}

const settingsColumns = "endpoint, bucket, prefix, region, access_key, verified_at, updated_at"

func (s *StorageSettings) fields() []any {
	return []any{&s.Endpoint, &s.Bucket, &s.Prefix, &s.Region, &s.AccessKey, &s.VerifiedAt, &s.UpdatedAt}
}

// settings reads the own bucket of orgID on the connections of the keys, which
// a caller that holds every shared one does not block; errNoStorage without one.
func (s *Stores) settings(ctx context.Context, orgID uuid.UUID) (row storageRow, err error) {
	ctx, cancel := context.WithTimeout(ctx, settingsWait)
	defer cancel()
	err = dbx.ReadInOrg(s.keys.Pool(), orgID, uuid.Nil, func(r *dbx.Read) error {
		return r.QueryRow(ctx, "SELECT "+settingsColumns+", secret_ciphertext, secret_key_id FROM org_storage WHERE org_id = $1", orgID).
			Scan(append(row.fields(), &row.secret, &row.keyID)...)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		s.Forget(orgID)
		return storageRow{}, errNoStorage
	}
	if err != nil {
		return storageRow{}, fmt.Errorf("orglife: read the own bucket: %w", err)
	}
	return row, nil
}

// Storage manages the own bucket of the caller's organization.
type Storage struct {
	pool   *pgxpool.Pool
	stores *Stores
}

// NewStorage returns the Storage that changes the settings stores reads.
func NewStorage(pool *pgxpool.Pool, stores *Stores) *Storage {
	return &Storage{pool: pool, stores: stores}
}

// Get returns the own bucket and the number of recordings in it; without one nil
// and the number of recordings in any earlier one.
func (s *Storage) Get(ctx context.Context) (in *StorageSettings, left int64, err error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	if err != nil {
		return nil, 0, err
	}
	err = dbx.InOrgReadOnly(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		var row StorageSettings
		place := kindOwn + "%"
		switch err := tx.QueryRow(ctx, "SELECT "+settingsColumns+" FROM org_storage WHERE org_id = $1", p.OrgID).Scan(row.fields()...); {
		case err == nil:
			in, place = &row, row.place()
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		left, err = recordingsLeft(ctx, tx, p.OrgID, place)
		return err
	})
	if err != nil {
		return nil, 0, fmt.Errorf("orglife: get storage: %w", err)
	}
	return in, left, nil
}

// StorageChange is what Set did.
type StorageChange struct {
	Settings StorageSettings
	// Left counts the recordings of the bucket that was set before, when its place
	// changed: they cannot be read until its settings return.
	Left int64
	// TestObjectLeft: a default retention keeps the object of the check in the bucket.
	TestObjectLeft bool
}

// Set checks the bucket in and makes it the own bucket (org_storage.set). An
// empty secret keeps the stored one, but only for the same endpoint, bucket and
// access key: it never goes to another one.
func (s *Storage) Set(ctx context.Context, in StorageSettings, secret string) (StorageChange, error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner)
	if err != nil {
		return StorageChange{}, err
	}
	if err := s.stores.allowOwn(ctx, p.OrgID); err != nil {
		return StorageChange{}, err
	}
	if in, err = in.normalize(); err != nil {
		return StorageChange{}, err
	}
	if secret == "" {
		if secret, err = s.storedSecret(ctx, p.OrgID, in); err != nil {
			return StorageChange{}, err
		}
	}
	if err := s.limitChecks(ctx, p.OrgID); err != nil {
		return StorageChange{}, err
	}
	out := StorageChange{Settings: in}
	if out.TestObjectLeft, err = s.stores.check(ctx, p.OrgID, in, secret); err != nil {
		return StorageChange{}, err
	}
	ct, keyID, err := s.stores.keys.Seal(ctx, p.OrgID, []byte(secret))
	if err != nil {
		return StorageChange{}, fmt.Errorf("orglife: seal the secret of the own bucket: %w", err)
	}
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		out.Left, err = s.save(ctx, tx, p, storageRow{in, ct, keyID}, &out.Settings)
		return err
	})
	if err != nil {
		return StorageChange{}, err
	}
	return out, nil
}

// limitChecks counts one check of the bucket of orgID; a counter that fails refuses too.
func (s *Storage) limitChecks(ctx context.Context, orgID uuid.UUID) error {
	switch ok, err := rate.Allow(ctx, s.pool, "org_storage:"+orgID.String(), StorageChecks, time.Hour); {
	case err != nil:
		return fmt.Errorf("orglife: count the checks of the own bucket: %w", err)
	case !ok:
		return fmt.Errorf("too many checks of the bucket, try again later: %w", apperr.ErrResourceExhausted)
	}
	return nil
}

// storedSecret is the secret of the own bucket of orgID, for in.
func (s *Storage) storedSecret(ctx context.Context, orgID uuid.UUID, in StorageSettings) (string, error) {
	row, err := s.stores.settings(ctx, orgID)
	switch {
	case errors.Is(err, errNoStorage):
		return "", invalid("secret_access_key: required")
	case err != nil:
		return "", err
	case row.Endpoint != in.Endpoint || row.Bucket != in.Bucket || row.AccessKey != in.AccessKey:
		return "", invalid("secret_access_key: required with another endpoint, bucket or access key")
	}
	secret, err := s.stores.keys.Open(ctx, orgID, row.secret, row.keyID)
	switch {
	case err == nil:
		return string(secret), nil
	case orgkey.Unavailable(err):
		return "", fmt.Errorf("the data key of the organization could not be read: %w", apperr.ErrUnavailable)
	}
	return "", fmt.Errorf("the stored secret cannot be opened; enter it again: %w", apperr.ErrFailedPrecondition)
}

// save writes row over the settings of the caller's organization; out gets what
// is stored, left is that of StorageChange.
func (s *Storage) save(ctx context.Context, tx pgx.Tx, p principal.Principal, row storageRow, out *StorageSettings) (left int64, err error) {
	var old StorageSettings
	err = tx.QueryRow(ctx, "SELECT "+settingsColumns+" FROM org_storage WHERE org_id = $1 FOR UPDATE", p.OrgID).Scan(old.fields()...)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("orglife: lock storage: %w", err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO org_storage (org_id, endpoint, bucket, prefix, region, access_key, secret_ciphertext, secret_key_id, verified_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())
		ON CONFLICT (org_id) DO UPDATE SET endpoint = EXCLUDED.endpoint, bucket = EXCLUDED.bucket, prefix = EXCLUDED.prefix,
			region = EXCLUDED.region, access_key = EXCLUDED.access_key, secret_ciphertext = EXCLUDED.secret_ciphertext,
			secret_key_id = EXCLUDED.secret_key_id, verified_at = EXCLUDED.verified_at, updated_at = now()
		RETURNING `+settingsColumns,
		p.OrgID, row.Endpoint, row.Bucket, row.Prefix, row.Region, row.AccessKey, row.secret, row.keyID).Scan(out.fields()...); err != nil {
		return 0, fmt.Errorf("orglife: save storage: %w", err)
	}
	if old.place() != row.place() { // without old settings no recording has the place
		if left, err = recordingsLeft(ctx, tx, p.OrgID, old.place()); err != nil {
			return 0, err
		}
	}
	return left, changed(ctx, tx, p, "org_storage.set", row.StorageSettings)
}

// Delete removes the settings (org_storage.delete), not the bucket or an object
// in it, and returns the number of recordings that cannot be read until the
// settings return.
func (s *Storage) Delete(ctx context.Context) (left int64, err error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner)
	if err != nil {
		return 0, err
	}
	err = dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) error {
		var old StorageSettings
		err := tx.QueryRow(ctx, "DELETE FROM org_storage WHERE org_id = $1 RETURNING "+settingsColumns, p.OrgID).Scan(old.fields()...)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no own recording bucket: %w", apperr.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("orglife: delete storage: %w", err)
		}
		if left, err = recordingsLeft(ctx, tx, p.OrgID, old.place()); err != nil {
			return err
		}
		return changed(ctx, tx, p, "org_storage.delete", old)
	})
	if err != nil {
		return 0, err
	}
	s.stores.Forget(p.OrgID)
	return left, nil
}

// recordingsLeft counts the recordings of orgID whose store is LIKE place.
func recordingsLeft(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, place string) (n int64, err error) {
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM recording WHERE org_id = $1 AND store LIKE $2", orgID, place).Scan(&n); err != nil {
		return 0, fmt.Errorf("orglife: count recordings: %w", err)
	}
	return n, nil
}

// changed audits a change of the settings and tells the replicas.
func changed(ctx context.Context, tx pgx.Tx, p principal.Principal, action string, in StorageSettings) error {
	if err := auditlog.Write(ctx, tx, auditlog.Event{OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: action,
		TargetType: "org_storage", TargetID: p.OrgID.String(), IP: clientip.From(ctx),
		Data: map[string]any{"endpoint": in.Endpoint, "bucket": in.Bucket, "prefix": in.Prefix, "region": in.Region}}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", pgnotify.OrgStateChanged, p.OrgID.String()); err != nil {
		return fmt.Errorf("orglife: notify: %w", err)
	}
	return nil
}
