package app

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// tunnelApps opens and checks the app sessions of the https front for the
// tunnel, always in the caller's pool and organization; bearer verifies
// access tokens (nil: none are taken).
type tunnelApps struct {
	sessions *session.Service
	gateways *inventory.Gateways
	ids      *identity.Service
	agents   *agentic.Service
	bearer   identity.BearerVerifier
}

// newTunnelApps is the app sessions of s for the tunnel, with access tokens
// verified by bearer.
func newTunnelApps(s *services, bearer identity.BearerVerifier) tunnelApps {
	return tunnelApps{sessions: s.Sessions, gateways: s.Gateways, ids: s.Identity, agents: s.Agents, bearer: bearer}
}

func (a tunnelApps) RedeemCode(ctx context.Context, gw tunnel.Gateway, resourceID uuid.UUID, code, state string) (tunnel.AppRef, string, error) {
	s, token, err := a.sessions.RedeemAppCode(ctx, gw.OrgID, gw.ID, resourceID, code, state)
	if err != nil {
		return tunnel.AppRef{}, "", err
	}
	return appRef(s), token, nil
}

// RedeemToken opens (or finds) the app session of an access token of the
// pool's organization with a live CLI session; an agent's needs its run.
func (a tunnelApps) RedeemToken(ctx context.Context, gw tunnel.Gateway, resourceID uuid.UUID, raw string) (tunnel.AppRef, error) {
	sub, err := a.tokenSubject(ctx, gw.OrgID, raw)
	if err != nil {
		return tunnel.AppRef{}, err
	}
	s, err := a.sessions.RedeemAppToken(ctx, gw.OrgID, gw.ID, resourceID, sha256.Sum256([]byte(raw)), sub)
	if err != nil {
		return tunnel.AppRef{}, err
	}
	return appRef(s), nil
}

// tokenSubject is the subject of access token raw: its signature, expiry and
// organization (orgID only), a live CLI session of a member and, for an
// agent's token, a run of that agent and sponsor that may act.
func (a tunnelApps) tokenSubject(ctx context.Context, orgID uuid.UUID, raw string) (session.TokenSubject, error) {
	if a.bearer == nil {
		return session.TokenSubject{}, fmt.Errorf("access tokens not taken: %w", apperr.ErrUnauthenticated)
	}
	c, err := a.bearer.VerifyAccessToken(ctx, raw)
	if err != nil {
		return session.TokenSubject{}, fmt.Errorf("access token: %w", apperr.ErrUnauthenticated)
	}
	if c.OrgID != orgID {
		return session.TokenSubject{}, fmt.Errorf("access token of another organization: %w", apperr.ErrPermissionDenied)
	}
	p, err := a.ids.AuthenticateAccessToken(ctx, a.bearer, raw)
	if err != nil {
		return session.TokenSubject{}, err
	}
	if p.RunID != nil {
		run, err := a.agents.CheckRun(ctx, orgID, *p.RunID)
		if err != nil {
			return session.TokenSubject{}, err
		}
		if run.SponsorID != p.UserID || p.AgentID == nil || run.AgentID != *p.AgentID {
			return session.TokenSubject{}, fmt.Errorf("access token of another run: %w", apperr.ErrPermissionDenied)
		}
	}
	return session.TokenSubject{UserID: p.UserID, CLISessionID: p.CLISessionID, AgentRunID: p.RunID, Expiry: c.Expiry}, nil
}

// Check is the live app session of a token hash in the pool with its member
// (login, teams) and, for an agent's, its run while it may act.
func (a tunnelApps) Check(ctx context.Context, gw tunnel.Gateway, tokenHash [32]byte) (tunnel.AppRef, error) {
	s, err := a.sessions.CheckAppSession(ctx, gw.OrgID, gw.ID, tokenHash)
	if err != nil {
		return tunnel.AppRef{}, err
	}
	ref := appRef(s)
	if ref.User, err = a.member(ctx, gw.OrgID, s.UserID); err != nil {
		return tunnel.AppRef{}, err
	}
	if s.AgentRunID != nil {
		run, err := a.agents.CheckRun(ctx, gw.OrgID, *s.AgentRunID)
		if err != nil {
			return tunnel.AppRef{}, err
		}
		if run.SponsorID != s.UserID {
			return tunnel.AppRef{}, fmt.Errorf("app session run of another sponsor: %w", apperr.ErrNotFound)
		}
		ref.User.Agent = agentRef(run)
	}
	return ref, nil
}

// member is userID of orgID with its login and teams; a disabled member is refused.
func (a tunnelApps) member(ctx context.Context, orgID, userID uuid.UUID) (tunnel.User, error) {
	return tunnelUser(a.ids.LookupUser(ctx, orgID, userID))
}

// Revoke revokes the app session of a token hash in the pool (logout).
func (a tunnelApps) Revoke(ctx context.Context, gw tunnel.Gateway, tokenHash [32]byte) (bool, error) {
	return a.sessions.RevokeAppSession(ctx, gw.OrgID, gw.ID, tokenHash)
}

func (a tunnelApps) TLS(ctx context.Context, gw tunnel.Gateway) ([]byte, []byte, string, error) {
	t, err := a.gateways.AppsTLS(ctx, gw.OrgID, gw.ID)
	return t.CertPEM, t.KeyPEM, t.Domain, err
}

// appRef is s as the tunnel names it, without its member; its binding is
// its browser (web:) or CLI (cli:) session.
func appRef(s session.AppSession) tunnel.AppRef {
	ref := tunnel.AppRef{ID: s.ID, ResourceID: s.ResourceID, CLISessionID: s.CLISessionID, ExpiresAt: s.ExpiresAt}
	switch {
	case s.UserSessionID != nil:
		ref.Binding = "web:" + s.UserSessionID.String()
	case s.CLISessionID != nil:
		ref.Binding = "cli:" + s.CLISessionID.String()
	}
	return ref
}
