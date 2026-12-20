package oauth

import (
	"context"
	"net/url"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/identity/oauth/dbq"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Consent to a URL client (an MCP client) creates the agent it acts as. The
// client's name is the one its document had at /oauth/authorize, stored as
// the request's client_hostname; it names the agent and the cli_session.

// allowedCIMD: URL clients are served and the caller's organization accepts
// clientID (Clients.Allowed; its errors as they are).
func (p *Provider) allowedCIMD(ctx context.Context, pr principal.Principal, clientID string) error {
	if p.clients == nil || p.agents == nil {
		return errNoRequest
	}
	return p.clients.Allowed(ctx, pr.OrgID, clientID)
}

// describeCIMD is what the consent page shows of the URL client's pending
// request r: its name and URI, the host of its redirect_uri and the agent
// consent would create. It creates nothing. The URI is informational: a
// document that cannot be resolved now leaves it empty, as Approve needs
// no document either.
func (p *Provider) describeCIMD(ctx context.Context, pr principal.Principal, r dbq.GetPendingAuthRequestRow) (ClientInfo, error) {
	if err := p.allowedCIMD(ctx, pr, r.ClientID); err != nil {
		return ClientInfo{}, err
	}
	name, limits, err := p.agents.PreviewAgent(ctx, pr.OrgID, pr.UserID, r.ClientHostname)
	if err != nil {
		return ClientInfo{}, err
	}
	info := clientInfo(r)
	if md, err := p.clients.Resolve(ctx, r.ClientID); err == nil {
		info.ClientURI = md.ClientURI
	}
	info.ClientName, info.AgentName, info.Limits = r.ClientHostname, name, limits
	info.Hostname = ""
	if u, err := url.Parse(r.RedirectUri); err == nil {
		info.Hostname = u.Hostname()
	}
	return info, nil
}

// approveCIMD approves the URL client's request id as the caller: after the
// domain check, the caller's agent of the client name (EnsureAgent) is bound
// to the request and the consent audited as mcp.consent, in one transaction.
func (p *Provider) approveCIMD(ctx context.Context, pr principal.Principal, id uuid.UUID, r dbq.GetPendingAuthRequestRow) (string, error) {
	if err := p.allowedCIMD(ctx, pr, r.ClientID); err != nil {
		return "", err
	}
	agentID, err := p.agents.EnsureAgent(ctx, pr.OrgID, pr.UserID, r.ClientHostname)
	if err != nil {
		return "", err
	}
	err = dbx.System(ctx, p.pool, dbx.ReasonLogin, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if err := lockCaller(ctx, q, pr); err != nil {
			return err
		}
		n, err := q.ApproveAuthRequest(ctx, dbq.ApproveAuthRequestParams{ID: id, UserID: &pr.UserID, OrgID: &pr.OrgID,
			AgentID: &agentID, IdpBound: pr.IdPBound, SessionID: &pr.SessionID})
		if err == nil && n == 0 {
			return errNoRequest
		}
		if err != nil {
			return err
		}
		return auditlog.Write(ctx, tx, auditlog.Event{
			OrgID: &pr.OrgID, ActorUserID: &pr.UserID, ActorKind: "user", Action: "mcp.consent",
			TargetType: "agent", TargetID: agentID.String(), IP: clientip.From(ctx),
			Data: map[string]any{"client_id": r.ClientID, "agent_id": agentID.String()},
		})
	})
	if err != nil {
		return "", err
	}
	return p.callbackURL(id), nil
}
