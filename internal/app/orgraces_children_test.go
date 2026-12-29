package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"path"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/notify"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const (
	raceCreateChild = "create a child organization"
	raceDetach      = "detach a child organization"
	raceParents     = raceOwners + " AND o.state = 'active' AND o.parent_id IS NULL"
	// raceChildren is how many child organizations there are at most: they keep their
	// parents from being deleted.
	raceChildren = 2
)

// createChild invites the owner of a child of the organization of p (inviteToChild), an
// account that exists, who then accepts. Another operation can come between the two.
func (x *orgRaces) createChild(ctx context.Context, r *rand.Rand, p principal.Principal) error {
	_, user, err := x.pick(ctx, r, raceMembers)
	if err != nil {
		return err
	}
	var email string
	err = x.sys.QueryRow(ctx, "SELECT email FROM users WHERE id = $1", user).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := x.inviteToChild(principal.With(ctx, p), p.OrgID, email); err != nil {
		return err
	}
	token, err := x.invitedBy(ctx, email)
	if err != nil {
		return err
	}
	_, err = x.d.Identity.AcceptInvite(principal.With(ctx, principal.Principal{UserID: user}), identity.AcceptInput{Token: token}, "test")
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23503" { // the account has been deleted meanwhile
		return apperr.ErrNotFound
	}
	return err
}

// inviteToChild invites email with sdk.Orgs to a child of parent whose owner never came, as
// the account was deleted: without another invitation it would keep its parent for ever.
// Otherwise it makes a new one, unless there are enough. A wait for a lock that has ended is
// a refusal.
func (x *orgRaces) inviteToChild(ctx context.Context, parent uuid.UUID, email string) error {
	var waiting *uuid.UUID
	var full bool
	err := x.sys.QueryRow(ctx, `SELECT (SELECT id FROM organization o WHERE parent_id = $1
			AND NOT EXISTS (SELECT 1 FROM membership WHERE org_id = o.id AND support_request_id IS NULL) LIMIT 1),
		(SELECT count(*) >= $2 FROM organization WHERE parent_id IS NOT NULL)`, parent, raceChildren).Scan(&waiting, &full)
	switch {
	case err != nil:
		return err
	case waiting != nil:
		err = x.orgs.InviteOwner(ctx, *waiting, email)
	case full:
		return apperr.ErrFailedPrecondition
	default:
		_, err = x.orgs.Create(ctx, parent, uuid.NewString(), email)
	}
	if connect.CodeOf(err) == connect.CodeUnavailable {
		return errors.Join(err, apperr.ErrUnavailable)
	}
	return err
}

// raceOrgs is sdk.Orgs of a server with the services of d.
func raceOrgs(t *testing.T, d *services) (orgs sdk.Orgs) {
	t.Helper()
	host := hostmodules.New(hostmodules.Config{Pool: d.pool, Identity: d.Identity, Logger: slog.New(slog.DiscardHandler)},
		[]sdk.Module{{Name: "races", Init: func(_ context.Context, h sdk.Host) error { orgs = h.Orgs(); return nil }}})
	require.NoError(t, host.Init(t.Context(), http.NewServeMux(), nil))
	return orgs
}

// invitedBy is the token in the newest invitation to email.
func (x *orgRaces) invitedBy(ctx context.Context, email string) (token string, err error) {
	var raw []byte
	if err := x.sys.QueryRow(ctx, "SELECT args FROM river_job WHERE args->>'to' = $1 AND args->>'template' = 'invite' ORDER BY id DESC LIMIT 1", email).Scan(&raw); err != nil {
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
