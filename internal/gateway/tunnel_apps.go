package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// errAppAnswer is a CheckAppSession or RedeemAppCode answer the gateway
// cannot trust: an id that does not parse, no expiry, or an agent run not
// sponsored by the session's user. The session is refused.
var errAppAnswer = errors.New("app session: invalid answer")

// CheckAppSession resolves the app session of a token hash with its user,
// as AuthenticateUser answers it (country by ip, MFA age of the session's
// binding) and, for an agent's, its run.
func (c *tunnelClient) CheckAppSession(ctx context.Context, tokenHash [32]byte, ip netip.Addr) (AppSession, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.CheckAppSession(ctx, connect.NewRequest(&gatewayv1.CheckAppSessionRequest{
		TokenHash: tokenHash[:], ClientIp: ip.String()}))
	if err != nil {
		return AppSession{}, err
	}
	return appSessionOf(resp.Msg)
}

// appSessionOf is the app session of a CheckAppSession answer m.
func appSessionOf(m *gatewayv1.CheckAppSessionResponse) (AppSession, error) {
	u, err := userOf(m.GetUser())
	if err != nil {
		return AppSession{}, err
	}
	if a := m.GetUser().GetAgent(); a != nil {
		id, ierr := uuid.Parse(a.GetAgentId())
		run, rerr := uuid.Parse(a.GetRunId())
		if ierr != nil || rerr != nil || a.GetSponsorUserId() != u.ID.String() {
			return AppSession{}, errAppAnswer
		}
		u.Agent = newAgent(id, run, a.GetLimits())
	}
	id, ierr := uuid.Parse(m.GetSessionId())
	res, rerr := uuid.Parse(m.GetResourceId())
	cli, cerr := cliSessionOf(m)
	if ierr != nil || rerr != nil || cerr != nil || m.GetExpiresAt() == nil {
		return AppSession{}, errAppAnswer
	}
	return AppSession{ID: id, User: u, ResourceID: res, CLISessionID: cli}, nil
}

// cliSessionOf is the CLI session m names; uuid.Nil: none, also from a server
// that does not know the field.
func cliSessionOf(m *gatewayv1.CheckAppSessionResponse) (uuid.UUID, error) {
	if m.GetCliSessionId() == "" {
		return uuid.Nil, nil
	}
	return uuid.Parse(m.GetCliSessionId())
}

// RedeemAppCode spends a login code with the state of its browser for
// resourceID: the new app session, its token and when it ends.
func (c *tunnelClient) RedeemAppCode(ctx context.Context, resourceID uuid.UUID, code, state string, ip netip.Addr) (uuid.UUID, string, time.Time, error) {
	return c.redeemApp(ctx, &gatewayv1.RedeemAppCodeRequest{By: &gatewayv1.RedeemAppCodeRequest_Code{Code: code}, State: state,
		ResourceId: resourceID.String(), ClientIp: ip.String()})
}

// RedeemAccessToken opens the app session of an access token (Werbot-Token)
// for resourceID; the token is its own app session token.
func (c *tunnelClient) RedeemAccessToken(ctx context.Context, resourceID uuid.UUID, token string, ip netip.Addr) (uuid.UUID, time.Time, error) {
	id, _, exp, err := c.redeemApp(ctx, &gatewayv1.RedeemAppCodeRequest{By: &gatewayv1.RedeemAppCodeRequest_AccessToken{AccessToken: token},
		ResourceId: resourceID.String(), ClientIp: ip.String()})
	return id, exp, err
}

func (c *tunnelClient) redeemApp(ctx context.Context, r *gatewayv1.RedeemAppCodeRequest) (uuid.UUID, string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.RedeemAppCode(ctx, connect.NewRequest(r))
	if err != nil {
		return uuid.Nil, "", time.Time{}, err
	}
	id, err := uuid.Parse(resp.Msg.GetSessionId())
	if err != nil || resp.Msg.GetExpiresAt() == nil {
		return uuid.Nil, "", time.Time{}, errAppAnswer
	}
	return id, resp.Msg.GetToken(), resp.Msg.GetExpiresAt().AsTime(), nil
}

// RevokeAppSession revokes the app session of a token hash in this
// instance's pool (logout) and reports whether one was live.
func (c *tunnelClient) RevokeAppSession(ctx context.Context, tokenHash [32]byte) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.RevokeAppSession(ctx, connect.NewRequest(&gatewayv1.RevokeAppSessionRequest{TokenHash: tokenHash[:]}))
	if err != nil {
		return false, err
	}
	return resp.Msg.GetRevoked(), nil
}

// GetGatewayTLSCert returns the apps certificate of this instance's pool,
// with its key, the apps domain and the web UI URL. The key never leaves
// the returned certificate.
func (c *tunnelClient) GetGatewayTLSCert(ctx context.Context) (cert tls.Certificate, domain, webURL string, err error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.GetGatewayTLSCert(ctx, connect.NewRequest(&gatewayv1.GetGatewayTLSCertRequest{}))
	if err != nil {
		return tls.Certificate{}, "", "", err
	}
	m := resp.Msg
	if cert, err = tls.X509KeyPair([]byte(m.GetCertPem()), []byte(m.GetKeyPem())); err != nil {
		return tls.Certificate{}, "", "", errors.New("apps certificate: invalid certificate or key in response")
	}
	return cert, m.GetDomain(), m.GetWebUrl(), nil
}
