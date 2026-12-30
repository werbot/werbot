package session

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Service records sessions and their end and tells the session hooks of the
// modules about every session it closes.
type Service struct {
	pool  *pgxpool.Pool
	hooks []endHook
	apps  appTTLs // zero: AppCodeTTL and AppIdleTimeout; tests shorten them
	// headerSSO is set by SetHeaderSSOCheck; nil records nothing.
	headerSSO HeaderSSOCheck
	jobsClock
}

// New returns a Service over pool.
func New(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// Start records a new open session and audits "session.start", marked
// break_glass under an active break-glass grant of the user and front "web"
// for a web session. The gateway
// names the user, which the server does not trust: a user who is not a member
// of the organization, a disabled one, or a temporary one whose support access
// has ended is apperr.ErrNotFound and gets no session. An ssh
// resource that requires host certificates starts only on an instance that
// reported HostCertCapability (else ErrHostCertUnsupported), and no session starts
// in an organization that is not active (the errors of orgstate). p.Guard, when
// set, runs in the same transaction before the insert, after checkRevoked:
// the revoke paths lock the membership before the agent runs, and so does Start.
// A child (p.ParentID) starts only under its open parent, else ErrParentNotFound.
func (s *Service) Start(ctx context.Context, p Start) (uuid.UUID, error) {
	if err := p.defaults(); err != nil {
		return uuid.Nil, err
	}
	id, err := s.record(ctx, p)
	if errors.Is(err, errAskSupport) {
		return s.startSupport(ctx, p)
	}
	return id, err
}

// record is one try of Start: a transaction that leaves everything or nothing. A session
// of support is errAskSupport while p.Support is set.
func (s *Service) record(ctx context.Context, p Start) (uuid.UUID, error) {
	var id uuid.UUID
	err := dbx.InOrg(ctx, s.pool, p.OrgID, p.UserID, func(tx pgx.Tx) (err error) {
		if err := checkRevoked(ctx, tx, p); err != nil {
			return err
		}
		if err := checkAppSession(ctx, tx, p); err != nil {
			return err
		}
		if err := p.admit(ctx, tx); err != nil {
			return err
		}
		id, err = insertSession(ctx, tx, p)
		return err
	})
	if errors.Is(err, errNotMember) || errors.Is(err, ErrHostCertUnsupported) || errors.Is(err, ErrInstanceRemoving) || errors.Is(err, ErrSessionsRevoked) || errors.Is(err, errAskSupport) || errors.Is(err, ErrParentNotFound) {
		return uuid.Nil, err
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("session: start: %w", err)
	}
	return id, nil
}

// defaults sets the empty Kind, Front and Transport of p and refuses an unknown Front or Transport
// and an app session where it does not belong (appSessionArgs).
func (p *Start) defaults() error {
	if p.Kind == "" {
		p.Kind = "terminal"
	}
	if p.Front == "" {
		p.Front = "ssh"
	}
	if p.Front != "ssh" && p.Front != "web" && p.Front != "https" {
		return fmt.Errorf("invalid session front %q: %w", p.Front, apperr.ErrInvalidArgument)
	}
	if p.Transport == "" {
		p.Transport = "tcp"
	}
	if !slices.Contains([]string{"tcp", "ws", "internal", "relay"}, p.Transport) {
		return fmt.Errorf("invalid session transport %q: %w", p.Transport, apperr.ErrInvalidArgument)
	}
	return p.appSessionArgs()
}

// insertSession inserts the session of p and its session.start audit row in one statement.
func insertSession(ctx context.Context, tx pgx.Tx, p Start) (uuid.UUID, error) {
	args := []any{p.OrgID, p.UserID, p.ResourceID, p.GatewayID, p.InstanceID, p.ClientIP, p.Kind, p.Target, p.Command, p.Classes, p.Paths,
		p.AgentRunID, p.ToolCallID, p.Front, p.Transport, p.AppSessionID, p.ParentID}
	data, agent, err := startData(ctx, tx, p)
	if err != nil {
		return uuid.Nil, err
	}
	audit, auditArgs, err := auditlog.InsertFrom(auditlog.Event{
		OrgID: &p.OrgID, ActorUserID: &p.UserID, ActorKind: "user", Action: "session.start",
		TargetType: "resource", TargetID: p.ResourceID.String(), IP: p.ClientIP, Data: data,
	}, "s", "id", "session_id", len(args)+1)
	if err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	var support bool
	var left *time.Duration
	err = tx.QueryRow(ctx, startSession+audit+") SELECT s.id, audit.support, "+accessLeft+" FROM m, s, audit", append(args, auditArgs...)...).Scan(&id, &support, &left)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errNotMember
	}
	if err == nil && support && p.Support != nil {
		return uuid.Nil, errAskSupport
	}
	if left != nil && p.AccessLeft != nil {
		*p.AccessLeft = *left
	}
	if err != nil || support { // support access is no usage of the organization
		return id, err
	}
	return id, recordStart(ctx, tx, p, agent)
}

// startData is the session.start audit data of p: its kind, target and transport, front
// "web" or "https" for a session not from ssh, the database asked for, the parent of a child and
// break_glass under an active break-glass grant.
// Its query also refuses an organization that is not active and an instance that is being
// removed or does not check the resource's host certificates, and returns the agent of p's run, nil without one.
func startData(ctx context.Context, tx pgx.Tx, p Start) (map[string]any, *uuid.UUID, error) {
	data := map[string]any{"kind": p.Kind, "target": p.Target, "transport": p.Transport}
	if p.Front != "ssh" {
		data["front"] = p.Front
	}
	if p.DBName != "" {
		data["db_name"] = p.DBName
	}
	if p.ParentID != nil {
		data["parent_id"] = p.ParentID.String()
	}
	var breakGlass, noHostCert, purging, removing bool
	var agent *uuid.UUID
	var state string
	err := tx.QueryRow(ctx, startChecks, p.OrgID, p.UserID, p.ResourceID, p.InstanceID, HostCertCapability, p.AgentRunID).
		Scan(&breakGlass, &noHostCert, &agent, &state, &purging, &removing)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, errNotMember
	}
	if err != nil {
		return nil, nil, err
	}
	if err := cmp.Or(orgstate.Check(state, purging), refusedBy(noHostCert, removing)); err != nil {
		return nil, nil, err
	}
	if breakGlass {
		data["break_glass"] = true
	}
	return data, agent, nil
}

// startSession inserts the session, only for an enabled member of the organization
// whose support access, if the membership is one, has not ended (no row otherwise:
// checkRevoked compares times only), with the request of that access, which marks the
// events of the session also when the membership is gone, and with the tool call only when
// it is one of the session's run, and opens the CTE of its audit row, which the
// caller appends.
const startSession = `WITH m AS (
	SELECT org_id, user_id, support_request_id, expires_at FROM membership
	WHERE org_id = $1 AND user_id = $2 AND disabled_at IS NULL AND (expires_at IS NULL OR expires_at > now())
), s AS (
	INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, kind, target, command, classes, paths,
		agent_run_id, tool_call_id, front, transport, app_session_id, parent_id, support_request_id)
	SELECT m.org_id, m.user_id, $3::uuid, $4::uuid, $5::uuid, $6::inet, $7::text, $8::text, NULLIF($9::text, ''), $10::text[], $11::text[],
		$12::uuid, (SELECT t.id FROM agent_tool_call t WHERE t.id = $13::uuid AND t.run_id = $12::uuid AND t.org_id = m.org_id), $14::text, $15::text,
		$16::uuid, $17::uuid, m.support_request_id
	FROM m
	RETURNING id
), audit AS (`

// accessLeft is what is left of the support access of the membership m of
// startSession, NULL for a regular member. Read when the session is there and never
// below 1 ms, so an access that ends meanwhile ends the session at once.
const accessLeft = "CASE WHEN m.expires_at IS NOT NULL THEN greatest(m.expires_at - clock_timestamp(), interval '1 millisecond') END"

var errNotMember = fmt.Errorf("user not found: %w", apperr.ErrNotFound)

// End closes an open session of instanceID, also one that the server has ended as
// gateway_lost meanwhile. A repeat call is a no-op; a session of another instance or
// organization is apperr.ErrNotFound. A non-nil c stores the final counters, never below
// the current ones. A non-nil r (tunnel passes one only with a command, an exit code, an
// output hash, queries or secret fetches) stores the command, classes and paths of a
// console session, the exit code and output hash of an exec and the query count, and
// audits the secret fetches, in the first close by the gateway only. That tells the
// session hooks (AddEndHook), again after a gateway_lost.
func (s *Service) End(ctx context.Context, orgID, instanceID, id uuid.UUID, reason string, c *Counters, r *Result) error {
	if c == nil {
		c = &Counters{}
	}
	if r == nil {
		r = &Result{}
	}
	hooks := s.activeHooks(ctx, orgID)
	return dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		st := newStore(tx)
		res, err := st.EndSession(ctx, dbq.EndSessionParams{ID: id, OrgID: orgID, InstanceID: instanceID, Reason: reason,
			BytesUp: c.BytesUp, BytesDown: c.BytesDown, DatagramsUp: c.DatagramsUp, DatagramsDown: c.DatagramsDown,
			Command: r.Command, Classes: r.Classes, Paths: r.Paths, ExitCode: r.ExitCode, OutputSha256: r.OutputSHA256, Queries: r.Queries})
		if errors.Is(err, pgx.ErrNoRows) {
			ok, err := st.SessionOfInstanceExists(ctx, dbq.SessionOfInstanceExistsParams{ID: id, OrgID: orgID, InstanceID: instanceID})
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("session not found: %w", apperr.ErrNotFound)
			}
			return nil
		}
		if err != nil {
			return err
		}
		if err := auditSecretFetches(ctx, tx, orgID, res, id, r.SecretFetches); err != nil {
			return err
		}
		if err := auditEnd(ctx, tx, "gateway", orgID, res, id, reason); err != nil {
			return err
		}
		if err := revokeAppSession(ctx, tx, orgID, id, reason); err != nil {
			return err
		}
		runEndHooks(ctx, tx, hooks, orgID, id)
		return nil
	})
}

// EndMissing closes the open sessions of instanceID that are absent from
// active and started over listDelay ago, tells the session hooks about each,
// and returns how many it closed.
func (s *Service) EndMissing(ctx context.Context, orgID, instanceID uuid.UUID, active []uuid.UUID, reason string) (int64, error) {
	var n int64
	hooks := s.activeHooks(ctx, orgID)
	err := dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		rows, err := newStore(tx).EndMissingSessions(ctx, dbq.EndMissingSessionsParams{
			OrgID: orgID, InstanceID: instanceID, Active: active, Reason: reason, ListDelaySecs: listDelay.Seconds()})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := auditEnd(ctx, tx, "gateway", orgID, r.ResourceID, r.ID, reason); err != nil {
				return err
			}
			runEndHooks(ctx, tx, hooks, orgID, r.ID)
		}
		n = int64(len(rows))
		return nil
	})
	return n, err
}

func auditEnd(ctx context.Context, tx pgx.Tx, actorKind string, orgID uuid.UUID, resourceID *uuid.UUID, id uuid.UUID, reason string) error {
	return auditlog.Write(ctx, tx, auditlog.Event{
		OrgID: &orgID, ActorKind: actorKind, Action: "session.end",
		TargetType: "resource", TargetID: targetOf(resourceID),
		Data: map[string]any{"session_id": id.String(), "reason": reason},
	})
}

// UpdateCounters stores the totals of the open sessions of instanceID in one
// statement; a total never lowers the stored one, other sessions are ignored.
func (s *Service) UpdateCounters(ctx context.Context, orgID, instanceID uuid.UUID, cs []Counters) error {
	if len(cs) == 0 {
		return nil
	}
	arg := dbq.UpdateSessionCountersParams{OrgID: orgID, InstanceID: instanceID}
	for _, c := range cs {
		arg.Ids = append(arg.Ids, c.SessionID)
		arg.BytesUp = append(arg.BytesUp, c.BytesUp)
		arg.BytesDown = append(arg.BytesDown, c.BytesDown)
		arg.DatagramsUp = append(arg.DatagramsUp, c.DatagramsUp)
		arg.DatagramsDown = append(arg.DatagramsDown, c.DatagramsDown)
	}
	return dbx.InOrg(ctx, s.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		return newStore(tx).UpdateSessionCounters(ctx, arg)
	})
}

// OpenAgentSession returns the agent run and resource of open session id of
// instanceID; a closed session, a child, a person's and another instance's are ErrNotFound.
func (s *Service) OpenAgentSession(ctx context.Context, orgID, instanceID, id uuid.UUID) (runID, resourceID uuid.UUID, err error) {
	var row dbq.OpenAgentSessionRow
	err = dbx.ReadInOrg(s.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		row, err = newStore(r).OpenAgentSession(ctx, dbq.OpenAgentSessionParams{ID: id, OrgID: orgID, InstanceID: instanceID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, uuid.Nil, fmt.Errorf("session not found: %w", apperr.ErrNotFound)
	}
	return row.AgentRunID, row.ResourceID, err
}
