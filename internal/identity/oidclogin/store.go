package oidclogin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oidclogin/dbq"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// Store keeps the IdPs (client secrets sealed) and the links' refresh tokens.
type Store struct {
	pool *pgxpool.Pool
	keys *orgkey.Keys
	svc  *identity.Service
}

var _ IdPStore = (*Store)(nil)

// NewStore returns the store; keys seals client secrets and refresh tokens with
// the key of their organization, svc keeps an owner who can sign in.
func NewStore(pool *pgxpool.Pool, keys *orgkey.Keys, svc *identity.Service) *Store {
	return &Store{pool: pool, keys: keys, svc: svc}
}

// errSeal marks a refresh token Link could not seal.
var errSeal = errors.New("seal refresh token")

// errNotFound answers an unknown IdP.
var errNotFound = fmt.Errorf("identity provider not found: %w", apperr.ErrNotFound)

// Get returns IdP id of any organization with its client secret opened: the
// public login routes look it up by id (dbx.ReasonLogin). The organization, and
// so its key, comes from the row. An IdP whose secret cannot be opened comes
// without the secret, beside the error.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (IdP, error) {
	var row dbq.IdpOidc
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GetIdP(ctx, id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return IdP{}, errNotFound
	}
	if err != nil {
		return IdP{}, err
	}
	idp, err := fromRow(row)
	if err != nil {
		return IdP{}, err
	}
	secret, err := s.keys.Open(ctx, row.OrgID, row.ClientSecretCiphertext, row.KeyID)
	if err != nil {
		return idp, fmt.Errorf("open client secret: %w", err)
	}
	idp.ClientSecret = string(secret)
	return idp, nil
}

// fromRow is the IdP of row without its secret.
func fromRow(r dbq.IdpOidc) (IdP, error) {
	idp := IdP{ID: r.ID, OrgID: r.OrgID, Name: r.Name, Issuer: r.Issuer, ClientID: r.ClientID, Scopes: r.Scopes,
		AllowSignup: r.AllowSignup, Enabled: r.Enabled, CreatedAt: r.CreatedAt}
	return idp, json.Unmarshal(r.ClaimsMapping, &idp.Mapping)
}

// Lookup returns the user linked to subject at idpID of orgID; ok is false
// without a link (dbx.ReasonLogin: the login has no user yet).
func (s *Store) Lookup(ctx context.Context, orgID, idpID uuid.UUID, subject string) (uuid.UUID, bool, error) {
	var userID uuid.UUID
	err := dbx.System(ctx, s.pool, dbx.ReasonLogin, func(tx pgx.Tx) (err error) {
		userID, err = dbq.New(tx).GetIdPLinkUser(ctx, dbq.GetIdPLinkUserParams{IdpID: idpID, Subject: subject, OrgID: orgID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	return userID, err == nil, err
}

// Link records the link l in the login transaction tx and marks it checked
// now: l.Refresh is sealed and stored, "" keeps the stored refresh token.
func (s *Store) Link(ctx context.Context, tx pgx.Tx, l Link) error {
	arg := dbq.UpsertIdPLinkParams{UserID: l.UserID, IdpID: l.IdPID, OrgID: l.OrgID, Subject: l.Subject}
	if l.Refresh != "" {
		sealed, keyID, err := s.SealRefresh(ctx, l.OrgID, l.Refresh)
		if err != nil {
			return fmt.Errorf("%w: %w", errSeal, err)
		}
		arg.RefreshCiphertext, arg.KeyID = sealed, &keyID
	}
	return dbq.New(tx).UpsertIdPLink(ctx, arg)
}

// SealRefresh seals an IdP refresh token of a member of orgID.
func (s *Store) SealRefresh(ctx context.Context, orgID uuid.UUID, refresh string) ([]byte, string, error) {
	return s.keys.Seal(ctx, orgID, []byte(refresh))
}

// StaleLinks claims up to limit links with a refresh token whose last check
// is older than olderThan, oldest first, and returns them with refresh tokens
// opened (dbx.ReasonMaintenance). A claimed link counts as checked now: a
// concurrent caller never gets it, and it comes back after olderThan. A link
// whose token cannot be opened, or whose next token could not be sealed, is part
// of the error, not of the links, and keeps its token: an organization without
// its key does not stop the checks of the others, whose links come next.
func (s *Store) StaleLinks(ctx context.Context, olderThan time.Duration, limit int) (links []Link, err error) {
	for {
		var rows []dbq.UserIdpLink
		failed := dbx.System(ctx, s.pool, dbx.ReasonMaintenance, func(tx pgx.Tx) (err error) {
			rows, err = dbq.New(tx).StaleLinks(ctx, dbq.StaleLinksParams{OlderSecs: olderThan.Seconds(), Lim: int32(min(limit, 1000))}) //nolint:gosec // capped
			return err
		})
		if failed != nil || len(rows) == 0 {
			return nil, errors.Join(err, failed)
		}
		links, failed = s.openLinks(ctx, rows)
		if err = errors.Join(err, failed); len(links) > 0 {
			return links, err
		}
	}
}

// UserStaleLinks claims, as StaleLinks does, the links of userID in orgID
// with a refresh token whose last check is older than olderThan.
func (s *Store) UserStaleLinks(ctx context.Context, orgID, userID uuid.UUID, olderThan time.Duration) ([]Link, error) {
	var rows []dbq.UserIdpLink
	err := dbx.InOrg(ctx, s.pool, orgID, userID, func(tx pgx.Tx) (err error) {
		rows, err = dbq.New(tx).UserStaleLinks(ctx, dbq.UserStaleLinksParams{OrgID: orgID, UserID: userID, OlderSecs: olderThan.Seconds()})
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.openLinks(ctx, rows)
}

// openLinks returns rows with their refresh tokens opened, each with the key of
// its own organization. The error counts the others per organization, with the
// first cause. A key that cannot be had is asked for once: each try can wait for
// seconds, and the links of other organizations wait behind it.
func (s *Store) openLinks(ctx context.Context, rows []dbq.UserIdpLink) ([]Link, error) {
	out := make([]Link, 0, len(rows))
	failed := map[uuid.UUID][]error{}
	noKey := map[uuid.UUID]error{}
	for _, r := range rows {
		var refresh string
		err := noKey[r.OrgID]
		if err == nil {
			refresh, noKey[r.OrgID], err = s.openLink(ctx, r)
		}
		if err != nil {
			failed[r.OrgID] = append(failed[r.OrgID], err)
			continue
		}
		out = append(out, Link{IdPID: r.IdpID, OrgID: r.OrgID, UserID: r.UserID, Subject: r.Subject, Refresh: refresh})
	}
	var errs []error
	for orgID, causes := range failed {
		errs = append(errs, fmt.Errorf("%d refresh tokens of organization %s not usable: %w", len(causes), orgID, causes[0]))
	}
	return out, errors.Join(errs...)
}

// openLink opens the refresh token of r and proves that the next one can be
// sealed. An IdP may replace the token when it is asked: without a key for the
// next one the user would be left with a used token. noKey is err when it
// concerns the key of the organization, not only this link. The token is opened
// first, since sealing makes a new key for an organization that lost its own.
func (s *Store) openLink(ctx context.Context, r dbq.UserIdpLink) (refresh string, noKey, err error) {
	plain, err := s.keys.Open(ctx, r.OrgID, r.RefreshCiphertext, deref(r.KeyID))
	if err != nil {
		if orgkey.Unavailable(err) {
			noKey = err // the database did not give the key
		}
		return "", noKey, err
	}
	if _, _, err = s.SealRefresh(ctx, r.OrgID, ""); err != nil {
		return "", err, err
	}
	return string(plain), nil, nil
}

// UpdateLink sets the last check of l to checkedAt; refresh nil keeps the
// stored token, "" drops it, anything else is sealed and stored.
func (s *Store) UpdateLink(ctx context.Context, l Link, refresh *string, checkedAt time.Time) error {
	arg := dbq.UpdateLinkParams{CheckedAt: checkedAt, KeepRefresh: refresh == nil, IdpID: l.IdPID, Subject: l.Subject, OrgID: l.OrgID}
	if refresh != nil && *refresh != "" {
		sealed, keyID, err := s.SealRefresh(ctx, l.OrgID, *refresh)
		if err != nil {
			return err
		}
		arg.RefreshCiphertext, arg.KeyID = sealed, &keyID
	}
	return dbx.System(ctx, s.pool, dbx.ReasonMaintenance, func(tx pgx.Tx) error {
		return dbq.New(tx).UpdateLink(ctx, arg)
	})
}

// RevokeLink drops the refresh token of l, which its IdP refused, and audits
// idp.recheck.revoke {idp_id, subject} by the system, in one transaction.
func (s *Store) RevokeLink(ctx context.Context, l Link) error {
	return dbx.InOrg(ctx, s.pool, l.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		err := dbq.New(tx).UpdateLink(ctx, dbq.UpdateLinkParams{CheckedAt: time.Now(), IdpID: l.IdPID, Subject: l.Subject, OrgID: l.OrgID})
		if err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &l.OrgID, ActorKind: "system", Action: "idp.recheck.revoke",
			TargetType: "user", TargetID: l.UserID.String(), Data: map[string]any{"idp_id": l.IdPID.String(), "subject": l.Subject}})
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
