package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// lookupRef runs a gateway lookup in orgID; no member row is ErrNotFound, a
// disabled member ErrMembershipDisabled. One statement returns the member
// with its teams, in one round trip.
func (s *Service) lookupRef(orgID uuid.UUID, q func(Store) (dbq.LookupLoginUserRow, error)) (UserRef, error) {
	return s.lookupRow(orgID, func(db dbq.DBTX) (dbq.LookupLoginUserRow, error) { return q(newStore(db)) })
}

// lookupRow is lookupRef for a query outside Store.
func (s *Service) lookupRow(orgID uuid.UUID, q func(dbq.DBTX) (dbq.LookupLoginUserRow, error)) (UserRef, error) {
	var (
		ref      UserRef
		disabled bool
	)
	err := dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(rd *dbx.Read) error {
		r, err := q(rd)
		ref, disabled = UserRef{UserID: r.ID, Login: r.Login, Role: r.Role, TeamIDs: r.TeamIds}, r.Disabled
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return UserRef{}, fmt.Errorf("user not found: %w", apperr.ErrNotFound)
	case err == nil && disabled:
		return UserRef{}, ErrMembershipDisabled
	}
	return ref, err
}

// LookupSSHKey returns the member of orgID who owns the key with fingerprintSHA256.
func (s *Service) LookupSSHKey(ctx context.Context, orgID uuid.UUID, fingerprintSHA256 string) (UserRef, error) {
	return s.lookupRef(orgID, func(st Store) (dbq.LookupLoginUserRow, error) {
		r, err := st.LookupSSHKeyUser(ctx, dbq.LookupSSHKeyUserParams{OrgID: orgID, FingerprintSha256: fingerprintSHA256})
		return dbq.LookupLoginUserRow(r), err
	})
}

// LookupLogin returns the member of orgID with the given login.
func (s *Service) LookupLogin(ctx context.Context, orgID uuid.UUID, login string) (UserRef, error) {
	return s.lookupRef(orgID, func(st Store) (dbq.LookupLoginUserRow, error) {
		return st.LookupLoginUser(ctx, dbq.LookupLoginUserParams{OrgID: orgID, Login: login})
	})
}

// LookupUser returns member userID of orgID.
func (s *Service) LookupUser(ctx context.Context, orgID, userID uuid.UUID) (UserRef, error) {
	return s.lookupRow(orgID, func(db dbq.DBTX) (dbq.LookupLoginUserRow, error) {
		r, err := dbq.New(db).LookupUserByID(ctx, dbq.LookupUserByIDParams{OrgID: orgID, UserID: userID})
		return dbq.LookupLoginUserRow(r), err
	})
}

// Membership returns the role of userID in orgID; no member row is
// ErrNotFound, a disabled member ErrMembershipDisabled. It implements
// oauth.Users.
func (s *Service) Membership(ctx context.Context, orgID, userID uuid.UUID) (string, error) {
	var r dbq.GetMemberRoleRow
	err := dbx.ReadInOrg(s.pool, orgID, userID, func(rd *dbx.Read) (err error) {
		r, err = newStore(rd).GetMemberRole(ctx, dbq.GetMemberRoleParams{OrgID: orgID, UserID: userID})
		return err
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", fmt.Errorf("member not found: %w", apperr.ErrNotFound)
	case err == nil && r.Disabled:
		return "", ErrMembershipDisabled
	}
	return r.Role, err
}
