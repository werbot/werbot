package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	raceCreateChild = "create a child organization"
	raceParents     = raceOwners + " AND o.state = 'active' AND o.parent_id IS NULL"
	// raceChildren is how many child organizations there are at most: they keep their
	// parents from being deleted.
	raceChildren = 2
)

// createChild makes a child of the organization of p and invites the owner, an account
// that exists, who then accepts. Another operation can come between the two.
func (x *orgRaces) createChild(ctx context.Context, r *rand.Rand, p principal.Principal) error {
	_, user, err := x.pick(ctx, r, raceMembers)
	if err != nil {
		return err
	}
	var token string
	if err := dbx.System(ctx, x.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		token, err = x.inviteToChild(principal.With(ctx, p), tx, p, user)
		return err
	}); err != nil {
		return err
	}
	_, err = x.d.Identity.AcceptInvite(principal.With(ctx, principal.Principal{UserID: user}), identity.AcceptInput{Token: token}, "test")
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" { // the account has been deleted meanwhile
		return apperr.ErrNotFound
	}
	return err
}

// inviteToChild invites user as the owner of a child of the organization of p (childOf) and
// returns the token.
func (x *orgRaces) inviteToChild(ctx context.Context, tx pgx.Tx, p principal.Principal, user uuid.UUID) (token string, err error) {
	if tag, err := tx.Exec(ctx, "SELECT FROM users WHERE id = $1 FOR KEY SHARE", p.UserID); err != nil || tag.RowsAffected() == 0 {
		return "", errors.Join(err, apperr.ErrPermissionDenied)
	}
	if err := orgstate.RequireActive(ctx, tx, p.OrgID); err != nil {
		return "", err
	}
	var email string
	err = tx.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", user).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", apperr.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	child, err := x.childOf(ctx, tx, p.OrgID)
	if err != nil {
		return "", err
	}
	if err := x.d.Identity.InviteOwner(ctx, tx, child, email); err != nil {
		return "", err
	}
	return x.invitedBy(ctx, tx, email)
}

// childOf is a child of parent whose owner never came, as the account was deleted: without
// another invitation it would keep its parent for ever. Otherwise it is a new one, unless
// there are enough.
func (x *orgRaces) childOf(ctx context.Context, tx pgx.Tx, parent uuid.UUID) (child uuid.UUID, err error) {
	var waiting *uuid.UUID
	var full bool
	if err := tx.QueryRow(ctx, `SELECT (SELECT id FROM organization o WHERE parent_id = $1
			AND NOT EXISTS (SELECT 1 FROM membership WHERE org_id = o.id AND support_request_id IS NULL) LIMIT 1),
		(SELECT count(*) >= $2 FROM organization WHERE parent_id IS NOT NULL)`, parent, raceChildren).Scan(&waiting, &full); err != nil {
		return uuid.Nil, err
	}
	switch {
	case waiting != nil:
		return *waiting, nil
	case full:
		return uuid.Nil, apperr.ErrFailedPrecondition
	}
	if child, err = x.d.Identity.CreateOrganization(ctx, tx, uuid.NewString(), uuid.Nil); err == nil {
		_, err = tx.Exec(ctx, "UPDATE organization SET parent_id = $2 WHERE id = $1", child, parent)
	}
	return child, err
}

// invitedBy is the token in the newest invitation to email.
func (x *orgRaces) invitedBy(ctx context.Context, tx pgx.Tx, email string) (token string, err error) {
	var raw []byte
	if err := tx.QueryRow(ctx, "SELECT args FROM river_job WHERE args->>'to' = $1 AND args->>'template' = 'invite' ORDER BY id DESC LIMIT 1", email).Scan(&raw); err != nil {
		return "", fmt.Errorf("the email of the invitation: %w", err)
	}
	var mail notify.SendEmailArgs
	if err := json.Unmarshal(raw, &mail); err != nil {
		return "", err
	}
	if raw, err = x.d.Box.Open(mail.SealedData, mail.KeyID); err != nil {
		return "", err
	}
	var data map[string]string
	err = json.Unmarshal(raw, &data)
	return path.Base(data["url"]), err
}
