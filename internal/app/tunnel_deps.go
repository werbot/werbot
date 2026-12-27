package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// newTunnelDeps adapts the domain services to the tunnel handler.
func newTunnelDeps(s *services, reg *metrics.Registry, logger *slog.Logger) tunnel.Deps {
	creds := tunnelCredentials{c: s.Credential, inv: s.Inventory, sessions: s.Sessions, acc: s.Access, ids: s.Identity, agents: s.Agents,
		pol: s.Policy, mcp: s.MCP, req: tunnelRequirements{s}}
	return tunnel.Deps{
		Gateways:     tunnelGateways{s.Gateways},
		Users:        tunnelUsers{s.Identity, s.Agents, s.Sessions},
		Resources:    tunnelResources{s.Inventory},
		Credentials:  creds,
		Snapshots:    activeSnapshots{tunnelSnapshots{s: s, logger: logger}},
		Sessions:     tunnelSessions{s.Sessions, s.Agents, s.Policy, openWait, make(chan struct{}, maxWaiting), make(chan struct{}, maxDeciding), newStartPlaces()},
		Recordings:   s.Recordings,
		Health:       tunnelResources{s.Inventory},
		Pools:        tunnelGateways{s.Gateways},
		Approvals:    tunnelApprovals{s.Access},
		Agents:       tunnelAgents{s.Agents},
		Relay:        bridger{s.Relay},
		MFA:          tunnelMFA{s.Identity},
		MCPTools:     tunnelMCPTools{s.Inventory},
		Refresh:      creds,
		TargetCerts:  s.Identity,
		SecretStores: tunnelSecretStores{s.Credential, s.MCP},
		ModuleCalls:  tunnelModuleCalls{s},
		Requirements: tunnelRequirements{s},
		WebURL:       s.MCP.webURL,
		Reads:        dbx.ReadPlaces(s.pool),
		Country:      s.Policy.Country,
		Metrics:      reg,
		Logger:       logger,
	}
}

// tunnelModuleCalls runs the gateway calls of the server's modules; it reads
// s.modules at call time (nil in tests without the module host: no call).
type tunnelModuleCalls struct{ s *services }

func (m tunnelModuleCalls) Call(ctx context.Context, gw tunnel.Gateway, method string, req []byte) ([]byte, error) {
	return m.s.modules.Call(ctx, sdk.GatewayCaller{OrgID: gw.OrgID, PoolID: gw.ID, InstanceID: gw.InstanceID}, method, req)
}

// tunnelGateways is inventory.Gateways with Authenticate returning the tunnel identity.
type tunnelGateways struct{ *inventory.Gateways }

func (g tunnelGateways) Authenticate(ctx context.Context, gatewayID, instanceID uuid.UUID, certSerial string) (tunnel.Gateway, error) {
	in, err := g.Gateways.Authenticate(ctx, gatewayID, instanceID, certSerial)
	if errors.Is(err, inventory.ErrNoInstance) {
		return tunnel.Gateway{}, tunnel.ErrNoInstance
	}
	if err != nil {
		return tunnel.Gateway{}, err
	}
	return tunnel.Gateway{ID: in.GatewayID, InstanceID: in.ID, OrgID: in.OrgID, CertSerial: in.CertSerial}, nil
}

// tunnelUsers resolves SSH clients to members with their teams, and agent
// certificates to their sponsor with the run.
type tunnelUsers struct {
	ids      *identity.Service
	agents   *agentic.Service
	sessions *session.Service
}

func (u tunnelUsers) ByFingerprint(ctx context.Context, orgID uuid.UUID, fingerprint string) (tunnel.User, error) {
	return tunnelUser(u.ids.LookupSSHKey(ctx, orgID, fingerprint))
}

func (u tunnelUsers) ByLogin(ctx context.Context, orgID uuid.UUID, login string) (tunnel.User, error) {
	return tunnelUser(u.ids.LookupLogin(ctx, orgID, login))
}

func (u tunnelUsers) ByCert(ctx context.Context, orgID uuid.UUID, id sshca.Identity) (tunnel.User, error) {
	usr, err := tunnelUser(u.ids.AuthenticateCert(ctx, orgID, id))
	if err != nil || id.RunID == nil {
		return usr, err
	}
	usr.Agent, err = agentOf(ctx, u.agents, orgID, usr.ID, id)
	return usr, err
}

func tunnelUser(ref identity.UserRef, err error) (tunnel.User, error) {
	if err != nil {
		return tunnel.User{}, err
	}
	return tunnel.User{ID: ref.UserID, Login: ref.Login, TeamIDs: ref.TeamIDs}, nil
}

// tunnelResources adds tunnel-typed health reports to inventory.Service.
type tunnelResources struct{ *inventory.Service }

func (r tunnelResources) ReportHealth(ctx context.Context, orgID, instanceID uuid.UUID, hs []tunnel.ResourceHealth) error {
	out := make([]inventory.Health, len(hs))
	for i, h := range hs {
		out[i] = inventory.Health(h)
	}
	return r.Service.ReportHealth(ctx, orgID, instanceID, out)
}

// tunnelSessions adapts session.Service to the tunnel types; Start records
// sessions only for members of the organization, an agent's only when its run
// counts the action (startAgent), one of support only when the policy allows it now
// (decideSupport), and those of one person a few at a time (startPlaced).
type tunnelSessions struct {
	*session.Service
	agents   *agentic.Service
	policy   *policy.Service
	openWait time.Duration
	waiting  chan struct{} // the starts that wait
	deciding chan struct{} // the starts of support that are decided now
	starts   *startPlaces  // the starts of each person
}

func (s tunnelSessions) Start(ctx context.Context, st tunnel.SessionStart) (uuid.UUID, error) {
	start := session.Start{OrgID: st.OrgID, UserID: st.UserID, ResourceID: st.ResourceID,
		GatewayID: st.GatewayID, InstanceID: st.InstanceID, ClientIP: st.ClientIP, Kind: st.Kind, Front: st.Front, Transport: st.Transport, Target: st.Target,
		Command: st.Command, Classes: st.Classes, Paths: st.Paths, AgentRunID: st.AgentRunID, ToolCallID: st.ToolCallID,
		DBName: st.DBName, AuthAt: st.AuthAt, AccessLeft: st.AccessLeft, AppSessionID: st.AppSessionID, ParentID: st.ParentID,
		Guard: actionGuard(s.agents, st), Support: s.decideSupport(st)}
	if st.AgentRunID == nil {
		if err := s.CheckMember(ctx, start); err != nil {
			return uuid.Nil, err
		}
		return s.startPlaced(ctx, ctx, start)
	}
	return s.startAgent(ctx, start)
}

func (s tunnelSessions) End(ctx context.Context, orgID, instanceID, id uuid.UUID, reason string, c *tunnel.Counters, r *tunnel.SessionResult) error {
	return s.Service.End(ctx, orgID, instanceID, id, reason, (*session.Counters)(c), (*session.Result)(r))
}

func (s tunnelSessions) UpdateCounters(ctx context.Context, orgID, instanceID uuid.UUID, cs []tunnel.Counters) error {
	out := make([]session.Counters, len(cs))
	for i, c := range cs {
		out[i] = session.Counters(c)
	}
	return s.Service.UpdateCounters(ctx, orgID, instanceID, out)
}

func (s tunnelSessions) Deny(ctx context.Context, orgID uuid.UUID, ds []tunnel.Denial) error {
	out := make([]session.Denial, len(ds))
	for i, d := range ds {
		out[i] = session.Denial(d)
	}
	return s.Service.Deny(ctx, orgID, out)
}
