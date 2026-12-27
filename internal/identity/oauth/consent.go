package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/netip"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// ClientInfo is what the consent page shows about a pending sign-in. A URL
// client also has its document's name and URI and the agent consent
// creates (name, limits); its Hostname is the host of its redirect_uri.
// OrgHint is the organization the client asked for, "" for none: unverified
// text of the request.
type ClientInfo struct {
	ClientID, Hostname string
	IP                 netip.Addr
	Scopes             []string
	OrgHint            string

	ClientName, ClientURI, AgentName string
	Limits                           *werbotv1.AgentLimits
}

var errNoRequest = fmt.Errorf("auth request: %w", apperr.ErrNotFound)

// requireCookie: only a browser session consents; a CLI token never
// approves another CLI.
func requireCookie(p principal.Principal) error {
	if p.AuthMethod != principal.AuthMethodCookie {
		return fmt.Errorf("consent needs a browser session: %w", apperr.ErrPermissionDenied)
	}
	return nil
}

// GetAuthRequest returns the pending (unapproved, live) request id. A URL
// client's agent is described only in the organization the client asked for:
// elsewhere the answer is the stored request (Hostname is the client's name;
// ClientName, ClientURI, AgentName and Limits are empty), so that the page
// gets the hint even where the caller's organization refuses the client.
func (p *Provider) GetAuthRequest(ctx context.Context, pr principal.Principal, id uuid.UUID) (ClientInfo, error) {
	if err := requireCookie(pr); err != nil {
		return ClientInfo{}, err
	}
	r, err := p.pendingRequest(ctx, pr, id)
	switch {
	case err != nil:
		return ClientInfo{}, err
	case r.ClientKind == ClientKindCIMD && matchOrgHint(r.OrgHint, pr.OrgID, r.OrgName) == nil:
		return p.describeCIMD(ctx, pr, r)
	}
	return clientInfo(r), nil
}

// pendingRequest reads the pending request id for the caller.
func (p *Provider) pendingRequest(ctx context.Context, pr principal.Principal, id uuid.UUID) (dbq.GetPendingAuthRequestRow, error) {
	return p.pendingRow(ctx, errNoRequest, func(q *dbq.Queries) (dbq.GetPendingAuthRequestRow, error) {
		return q.GetPendingAuthRequest(ctx, dbq.GetPendingAuthRequestParams{ID: id, CallerOrgID: pr.OrgID})
	})
}

// pendingRow reads a pending sign-in; no row is notFound.
func (p *Provider) pendingRow(ctx context.Context, notFound error, get func(*dbq.Queries) (dbq.GetPendingAuthRequestRow, error)) (dbq.GetPendingAuthRequestRow, error) {
	var r dbq.GetPendingAuthRequestRow
	err := dbx.System(ctx, p.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		var err error
		r, err = get(dbq.New(tx))
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return r, notFound
	}
	return r, err
}

// clientInfo is what the consent page shows of a pending row as stored.
func clientInfo(r dbq.GetPendingAuthRequestRow) ClientInfo {
	info := ClientInfo{ClientID: r.ClientID, Hostname: r.ClientHostname, Scopes: r.Scopes, OrgHint: r.OrgHint}
	if r.ClientIp != nil {
		info.IP = *r.ClientIp
	}
	return info
}

// ApproveAuthRequest binds the pending request id to the caller and returns
// the URL that hands the CLI its code (op's callback, through WebURL). A
// request for another organization is refused and stays pending. A URL
// client's consent also binds the agent it acts as (approveCIMD).
func (p *Provider) ApproveAuthRequest(ctx context.Context, pr principal.Principal, id uuid.UUID) (string, error) {
	if err := requireCookie(pr); err != nil {
		return "", err
	}
	if _, err := p.users.Membership(ctx, pr.OrgID, pr.UserID); err != nil {
		return "", err
	}
	r, err := p.pendingRequest(ctx, pr, id)
	if err != nil {
		return "", err
	}
	if err := matchOrgHint(r.OrgHint, pr.OrgID, r.OrgName); err != nil {
		return "", err
	}
	if err := p.limitApproval(ctx, pr.UserID); err != nil {
		return "", err
	}
	if r.ClientKind == ClientKindCIMD {
		return p.approveCIMD(ctx, pr, id, r)
	}
	if err := p.approve(ctx, pr, errNoRequest, func(ctx context.Context, tx pgx.Tx) (int64, error) {
		return dbq.New(tx).ApproveAuthRequest(ctx, dbq.ApproveAuthRequestParams{ID: id, UserID: &pr.UserID, OrgID: &pr.OrgID,
			IdpBound: pr.IdPBound, SessionID: &pr.SessionID})
	}); err != nil {
		return "", err
	}
	return p.callbackURL(id), nil
}

// DenyAuthRequest ends the pending request id; its callback URL hands the
// CLI interaction_required at once instead of a wait until expiry.
func (p *Provider) DenyAuthRequest(ctx context.Context, pr principal.Principal, id uuid.UUID) (string, error) {
	if err := requireCookie(pr); err != nil {
		return "", err
	}
	if err := p.update(ctx, errNoRequest, func(tx pgx.Tx) (int64, error) { return dbq.New(tx).DenyAuthRequest(ctx, id) }); err != nil {
		return "", err
	}
	return p.callbackURL(id), nil
}

// signIn is orgstate.SignIn of userID as the system: a transaction that opens a CLI session
// or approves one.
func signIn(ctx context.Context, pool *pgxpool.Pool, userID uuid.UUID, fn func(context.Context, pgx.Tx) error) error {
	return orgstate.SignIn(ctx, func(ctx context.Context, fn func(pgx.Tx) error) error {
		return dbx.System(ctx, pool, dbx.ReasonLogin, fn)
	}, userID, orgstate.ShareAccount, fn)
}

// approve runs fn, which binds a pending request to pr, under the locks of lockCaller; no row
// changed is notFound. While others hold it up the request stays pending (orgstate.ErrSignInBusy).
func (p *Provider) approve(ctx context.Context, pr principal.Principal, notFound error, fn func(context.Context, pgx.Tx) (int64, error)) error {
	return signIn(ctx, p.pool, pr.UserID, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockCaller(ctx, tx, pr); err != nil {
			return err
		}
		n, err := fn(ctx, tx)
		if err == nil && n == 0 {
			return notFound
		}
		return err
	})
}

// lockCaller locks pr's user and membership for a transaction that opens a CLI
// session or approves one, and refuses a caller whose own session has ended, or
// whose membership is disabled, since the request was authenticated. A new
// password or a revoke ends what it finds, so it waits for the transaction; a
// transaction that waited for it finds no session. The same holds for the sign-out
// of an organization that stops being active, which gets no session at all: it
// locks the organization before the sessions, and so does lockCaller.
func lockCaller(ctx context.Context, tx pgx.Tx, pr principal.Principal) error {
	q := dbq.New(tx)
	if _, err := q.LockMember(ctx, dbq.LockMemberParams{OrgID: pr.OrgID, UserID: &pr.UserID}); errors.Is(err, pgx.ErrNoRows) {
		return apperr.ErrUnauthenticated
	} else if err != nil {
		return err
	}
	if err := orgstate.RequireActive(ctx, tx, pr.OrgID); err != nil {
		return err
	}
	live, err := q.IsSessionLive(ctx, dbq.IsSessionLiveParams{SessionID: pr.SessionID, CliSessionID: pr.CLISessionID, UserID: pr.UserID})
	if err == nil && !live {
		return apperr.ErrUnauthenticated
	}
	return err
}

// callbackURL hands the client of request id its code or error.
func (p *Provider) callbackURL(id uuid.UUID) string {
	return p.webURL + "/oauth/authorize/callback?id=" + id.String()
}

// update runs a refusal, which locks nobody; no row changed is notFound.
func (p *Provider) update(ctx context.Context, notFound error, fn func(pgx.Tx) (int64, error)) error {
	return dbx.System(ctx, p.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		n, err := fn(tx)
		if err == nil && n == 0 {
			return notFound
		}
		return err
	})
}
