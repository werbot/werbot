package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/tlsca"
	"github.com/werbot/werbot/internal/platform/version"
	"github.com/werbot/werbot/internal/relay"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
	"github.com/werbot/werbot/sdk"
)

// newRelay is the relay of this replica under a new instance id; newServices
// builds it before jobs.NewClient, which takes its GC job. held is relay.Config.Held.
func newRelay(cfg config.Config, pool *pgxpool.Pool, ca *tlsca.CA, tickets relay.Tickets, plans *limits.Service, held func() string, reg *metrics.Registry, logger *slog.Logger) *relay.Relay {
	return relay.New(pool, ca, tickets, relay.Config{InstanceID: uuid.Must(uuid.NewV7()), InternalAddr: cfg.InternalAddr,
		InternalURL: cfg.InternalURL, Version: version.Version, WebURL: cfg.WebURL, Metrics: reg,
		Admit: relayLimit(pool, plans), Held: held}, logger)
}

// relayLimit is relay.Config.Admit by the plan of the organization. The relay
// counts its own streams; here the sessions open through any replica count.
func relayLimit(pool *pgxpool.Pool, plans *limits.Service) func(ctx context.Context, orgID uuid.UUID) (int64, error) {
	return func(ctx context.Context, orgID uuid.UUID) (limit int64, err error) {
		org := plans.For(ctx, orgID)
		err = dbx.InOrg(ctx, pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
			value, limited, err := org.Value(ctx, tx, sdk.LimitRelayConnections)
			switch {
			case err != nil || !limited: // one query without a limit
				return err
			case value == 0: // none allowed; for the relay 0 is no limit
				return &limits.LimitError{Limit: sdk.LimitRelayConnections}
			}
			limit = value
			return org.Check(ctx, tx, sdk.LimitRelayConnections)
		})
		return limit, err
	}
}

// startRelay runs r on ln until ctx ends; a failure (the server, the
// registry) goes to errc, which must have room for it. The channel closes
// once Run returned.
func startRelay(ctx context.Context, r *relay.Relay, ln net.Listener, errc chan<- error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := r.Run(ctx, ln); err != nil {
			errc <- fmt.Errorf("relay: %w", err)
		}
	}()
	return done
}

// ticketsAdapter is session.Service as relay.Tickets.
type ticketsAdapter struct{ s *session.Service }

func (a ticketsAdapter) CreateObserve(ctx context.Context, p principal.Principal, sessionID, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	t, err := a.s.CreateObserveTicket(ctx, p, sessionID, target)
	return t.ID, t.InstanceID, err
}

func (a ticketsAdapter) CreateTerminal(ctx context.Context, p principal.Principal, resource string, cols, rows int, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	t, err := a.s.CreateTerminalTicket(ctx, p, resource, cols, rows, target)
	return t.ID, t.InstanceID, err
}

func (a ticketsAdapter) CreateInternal(ctx context.Context, p principal.Principal, in relay.InternalTicket, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	t, err := a.s.CreateInternalTicket(ctx, p, session.InternalTicket(in), target)
	return t.ID, t.InstanceID, err
}

func (a ticketsAdapter) ClaimModerate(ctx context.Context, p principal.Principal, sessionID, ticketID, target uuid.UUID) (uuid.UUID, error) {
	t, err := a.s.ClaimModerateTicket(ctx, p, sessionID, ticketID, target)
	return t.InstanceID, err
}

func (a ticketsAdapter) CheckRelay(ctx context.Context, p principal.Principal, poolID uuid.UUID) error {
	return a.s.CheckRelayPool(ctx, p, poolID)
}

func (a ticketsAdapter) CreateRelay(ctx context.Context, p principal.Principal, poolID, target uuid.UUID) (uuid.UUID, uuid.UUID, error) {
	t, err := a.s.CreateRelayTicket(ctx, p, poolID, target)
	return t.ID, t.InstanceID, err
}

func (a ticketsAdapter) Consume(ctx context.Context, ticketID uuid.UUID) (relay.Ticket, error) {
	t, err := a.s.ConsumeStreamTicket(ctx, ticketID)
	return relay.Ticket{ID: t.ID, OrgID: t.OrgID, UserID: t.UserID, InstanceID: t.InstanceID, TargetServerID: t.TargetServerID,
		Mode: t.Mode, SessionID: t.SessionID, ResourceID: t.ResourceID, Cols: t.Cols, Rows: t.Rows}, err
}

func (a ticketsAdapter) SupportLeft(ctx context.Context, p principal.Principal) (time.Duration, error) {
	return a.s.SupportLeft(ctx, p)
}

// bridger is relay.Relay as tunnel.Bridger: the calling gateway instance
// must be the one the ticket is addressed to.
type bridger struct{ r *relay.Relay }

func (b bridger) Bridge(ctx context.Context, gw tunnel.Gateway, ticketID uuid.UUID, p tunnel.Pipe) error {
	return b.r.Bridge(relay.WithCaller(ctx, gw.OrgID, gw.InstanceID), ticketID, p)
}

// StreamOpenInfo is the mode and client address of an unexpired stream ticket
// of orgID addressed to instanceID; any other ticket is apperr.ErrNotFound.
func (s tunnelSessions) StreamOpenInfo(ctx context.Context, orgID, instanceID, ticketID uuid.UUID) (string, netip.Addr, error) {
	t, err := s.LookupStreamTicket(ctx, orgID, instanceID, ticketID)
	return t.Mode, t.ClientIP, err
}

// ByWebTicket resolves an unexpired stream ticket of orgID addressed to
// instanceID, spent or not (the gateway authenticates it before the relay
// spends it), to its member with teams; an exec or stream ticket of an agent
// run also to the run's agent (ticketRun). A member whose login now names
// another user is apperr.ErrNotFound.
func (u tunnelUsers) ByWebTicket(ctx context.Context, orgID, instanceID, ticketID uuid.UUID) (tunnel.User, tunnel.WebTicket, error) {
	t, err := u.sessions.LookupStreamTicket(ctx, orgID, instanceID, ticketID)
	if err != nil {
		return tunnel.User{}, tunnel.WebTicket{}, err
	}
	usr, err := tunnelUser(u.ids.LookupLogin(ctx, orgID, t.Login))
	if err != nil {
		return tunnel.User{}, tunnel.WebTicket{}, err
	}
	if usr.ID != t.UserID {
		return tunnel.User{}, tunnel.WebTicket{}, fmt.Errorf("stream ticket user changed: %w", apperr.ErrNotFound)
	}
	if t.AgentRunID != nil {
		if usr.Agent, err = u.ticketRun(ctx, t); err != nil {
			return tunnel.User{}, tunnel.WebTicket{}, err
		}
	}
	return usr, tunnel.WebTicket{Mode: t.Mode, Resource: t.ResourceName, SessionID: t.SessionID,
		Cols: t.Cols, Rows: t.Rows, ClientIP: t.ClientIP, UserSessionID: t.UserSessionID,
		Command: t.Command, Target: t.Target, AgentRunID: t.AgentRunID, ToolCallID: t.ToolCallID}, nil
}

// ticketRun is the agent run of ticket t while it may act (agentic.CheckRun)
// and is sponsored by the ticket's user; any other run is apperr.ErrNotFound.
func (u tunnelUsers) ticketRun(ctx context.Context, t session.StreamTicket) (*tunnel.AgentRef, error) {
	run, err := u.agents.CheckRun(ctx, t.OrgID, *t.AgentRunID)
	switch {
	case runRefused(err):
		return nil, fmt.Errorf("stream ticket run: %w", apperr.ErrNotFound)
	case err != nil:
		return nil, err
	case run.SponsorID != t.UserID:
		return nil, fmt.Errorf("stream ticket run of another sponsor: %w", apperr.ErrNotFound)
	}
	return agentRef(run), nil
}
