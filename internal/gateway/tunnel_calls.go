package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// ErrHostKeyMismatch is a target host key that differs from the pinned one.
var ErrHostKeyMismatch = errors.New("SSH host key mismatch")

// ErrLoginFailed is a refused or timed-out automatic login to the target (telnet).
var ErrLoginFailed = errors.New("login to the target failed")

// Secret is a revealed resource credential; it is never logged or stored.
// ref is the credential reference the pipeline resolves into Value.
type Secret struct {
	Kind     string
	Value    []byte
	Username string // the login name of the admin slot; "": from the resource config
	ref      string
}

// LogValue keeps the credential out of logs.
func (Secret) LogValue() slog.Value { return slog.StringValue("[redacted]") }

// Each unary call runs under callTimeout.

// AuthenticateUser resolves the user of an SSH key fingerprint, of a
// verified certificate, with the agent run of an agent certificate, or of a
// stream ticket, with the ticket and the agent run of an exec or stream one.
func (c *tunnelClient) AuthenticateUser(ctx context.Context, id Identity, ip netip.Addr) (User, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.AuthenticateUser(ctx, connect.NewRequest(authRequest(id, ip)))
	if err != nil {
		return User{}, err
	}
	u, err := userOf(resp.Msg)
	if err != nil {
		return User{}, err
	}
	if id.Method == "web-ticket" {
		return ticketUser(u, resp.Msg)
	}
	return withAgent(u, id.Cert, resp.Msg.GetAgent())
}

// userOf is the user of an AuthenticateUser answer, without its agent run.
func userOf(m *gatewayv1.AuthenticateUserResponse) (User, error) {
	u := User{Login: m.GetLogin(), Country: m.GetCountry(), MFAAgeSeconds: m.GetMfaAgeSeconds(), MFAMethod: m.GetMfaMethod(), AuthAt: timeOf(m.GetAuthenticatedAt())}
	var err error
	if u.ID, err = uuid.Parse(m.GetUserId()); err != nil {
		return User{}, errors.New("authenticate user: invalid user_id in response")
	}
	for _, s := range m.GetTeamIds() {
		id, err := uuid.Parse(s)
		if err != nil {
			return User{}, errors.New("authenticate user: invalid team_id in response")
		}
		u.TeamIDs = append(u.TeamIDs, id)
	}
	return u, nil
}

// errAgentMismatch is an AuthenticateUser answer whose agent run is not the
// one of the certificate: the user is refused, never taken as a person.
var errAgentMismatch = errors.New("authenticate user: agent does not match the certificate")

// withAgent is u with the agent run a of the answer for cert: the run of an
// agent certificate must come back as it is, sponsored by u, and only for one.
func withAgent(u User, cert *sshca.Identity, a *gatewayv1.AgentInfo) (User, error) {
	isAgent := cert != nil && cert.AgentID != nil
	switch {
	case !isAgent && a == nil:
		return u, nil
	case !isAgent || a == nil, a.GetAgentId() != cert.AgentID.String(), a.GetRunId() != cert.RunID.String(),
		a.GetSponsorUserId() != u.ID.String():
		return User{}, errAgentMismatch
	}
	u.Agent = newAgent(*cert.AgentID, *cert.RunID, a.GetLimits())
	return u, nil
}

// newAgent is agent id in run, authenticated now, with the run's limits l.
func newAgent(id, run uuid.UUID, l *gatewayv1.AgentLimits) *Agent {
	return &Agent{ID: id, RunID: run, AuthAt: time.Now(), Limits: AgentLimits{
		MaxRows: int(l.GetMaxRows()), MaxResultBytes: l.GetMaxResultBytes(),
		StatementTimeout: time.Duration(l.GetStatementTimeoutMs()) * time.Millisecond, MaxQueries: int(l.GetMaxQueries())}}
}

// errTicketAgent is an AuthenticateUser answer whose agent run does not
// match its stream ticket: the user is refused, never taken as a person.
var errTicketAgent = errors.New("authenticate user: agent does not match the stream ticket")

// ticketAgent is u with the agent run a of the answer for the stream ticket
// web: an exec or stream ticket needs the agent of exactly its run, sponsored
// by u; a terminal, observe or moderate ticket is a person's, never an agent's.
func ticketAgent(u User, web *gatewayv1.WebTicket, a *gatewayv1.AgentInfo) (User, error) {
	switch web.GetMode() {
	case "web", "observe", "moderate":
		if a == nil {
			return u, nil
		}
	case "exec", "stream":
		if a != nil && a.GetRunId() == web.GetAgentRunId() && a.GetSponsorUserId() == u.ID.String() {
			id, ierr := uuid.Parse(a.GetAgentId())
			run, rerr := uuid.Parse(a.GetRunId())
			if ierr == nil && rerr == nil {
				u.Agent = newAgent(id, run, a.GetLimits())
				return u, nil
			}
		}
	}
	return User{}, errTicketAgent
}

// ticketUser is u of a web identity's answer m, with its agent run and its
// stream ticket, which Open checks the request against.
func ticketUser(u User, m *gatewayv1.AuthenticateUserResponse) (User, error) {
	u, err := ticketAgent(u, m.GetWeb(), m.GetAgent())
	if err != nil {
		return User{}, err
	}
	wt, err := webTicketOf(m.GetWeb())
	if err != nil {
		return User{}, err
	}
	u.Ticket = &wt
	return u, nil
}

// authRequest asks for the user of id: by the stream ticket of a web
// identity, by the certificate's werbot identity, else by the key fingerprint.
func authRequest(id Identity, ip netip.Addr) *gatewayv1.AuthenticateUserRequest {
	r := &gatewayv1.AuthenticateUserRequest{ClientIp: ip.String(),
		By: &gatewayv1.AuthenticateUserRequest_FingerprintSha256{FingerprintSha256: id.Value}}
	if id.Method == "web-ticket" {
		r.By = &gatewayv1.AuthenticateUserRequest_WebTicket{WebTicket: id.Value}
	}
	if c := id.Cert; c != nil {
		r.By = &gatewayv1.AuthenticateUserRequest_Cert{Cert: &gatewayv1.CertIdentity{
			UserId: c.UserID.String(), CliSessionId: c.CLISessionID.String(), Login: c.Login, CertFingerprint: id.Value,
			AgentId: optionalID(c.AgentID), RunId: optionalID(c.RunID)}}
	}
	return r
}

// started is a session the server recorded: its credential, the admin slot
// when a module this instance runs asked for it (nil: none) and the
// modules it requires, ascending.
type started struct {
	ID       uuid.UUID
	Secret   Secret
	Admin    *Secret
	Required []string
}

// StartSession records a session of kind (target: host:port for a stream; an
// exec: its authorized command, cut to the wire bound, and classes; its
// front and transport; the database of a pre-session, cut to the wire bound;
// an agent's: its run and tool call) and reveals the resource credential.
func (c *tunnelClient) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes, paths []string, args startArgs) (started, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{
		UserId: userID.String(), ResourceId: resourceID.String(), ClientIp: ip.String(), Kind: string(kind), Target: target,
		Command: TruncateUTF8(command, 65536), Classes: classes, Paths: paths[:min(len(paths), shellclass.MaxPaths)],
		AgentRunId: idString(args.RunID), ToolCallId: idString(args.ToolCall), Front: args.Front, Transport: args.Transport,
		DbName: TruncateUTF8(args.DBName, 63), AuthenticatedAt: timestampOf(args.AuthAt), AppSessionId: idString(args.AppSessionID),
	}))
	if err != nil {
		return started{}, err
	}
	id, err := uuid.Parse(resp.Msg.GetSessionId())
	if err != nil {
		return started{}, errors.New("start session: invalid session_id in response")
	}
	cred := resp.Msg.GetCredential()
	if cred == nil {
		return started{}, errors.New("start session: no credential in response")
	}
	st := started{ID: id, Secret: secretOf(cred), Required: resp.Msg.GetRequiredModules()}
	if a := resp.Msg.GetAdminCredential(); a != nil {
		admin := secretOf(a)
		st.Admin = &admin
	}
	return st, nil
}

// EndSession closes a session with a gateway-side reason, its final counters
// and its console or exec result (nil: none); the counters get the session id
// the server requires, the result is cut to the wire bounds.
func (c *tunnelClient) EndSession(ctx context.Context, sessionID uuid.UUID, reason string, counters *gatewayv1.SessionCounters, r *recorder.SessionResult) error {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	if counters != nil {
		counters.SessionId = sessionID.String()
	}
	req := &gatewayv1.EndSessionRequest{SessionId: sessionID.String(), Reason: reason, Counters: counters}
	if r != nil {
		req.Command, req.Classes = TruncateUTF8(r.Command, 65536), r.Classes
		req.Paths = r.Paths[:min(len(r.Paths), shellclass.MaxPaths)]
		req.ExitCode, req.OutputSha256 = r.ExitCode, r.OutputSHA256
		req.Queries = r.Queries
		for _, f := range r.SecretFetches {
			version := int32(min(f.Version, math.MaxInt32)) //nolint:gosec // clamped to the wire type
			req.SecretFetches = append(req.SecretFetches, &gatewayv1.SecretFetch{Store: f.Store, Mount: f.Mount, Path: f.Path, Version: version,
				Error: f.Error, VersionId: f.VersionID, Refetch: f.Refetch})
		}
	}
	_, err := c.conn.Load().rpc.EndSession(ctx, connect.NewRequest(req))
	return err
}

// PinHostKey pins the target host key on first use; a different pinned key is ErrHostKeyMismatch.
func (c *tunnelClient) PinHostKey(ctx context.Context, resourceID uuid.UUID, alg string, key []byte) error {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	_, err := c.conn.Load().rpc.PinHostKey(ctx, connect.NewRequest(&gatewayv1.PinHostKeyRequest{
		ResourceId: resourceID.String(), Alg: alg, PublicKey: key,
	}))
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		return fmt.Errorf("%w: %w", ErrHostKeyMismatch, err)
	}
	return err
}

// UploadChunk sends one spooled recording chunk.
func (c *tunnelClient) UploadChunk(ctx context.Context, sessionID uuid.UUID, seq int, hash, gz []byte) error {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	_, err := c.conn.Load().rpc.UploadRecordingChunk(ctx, connect.NewRequest(&gatewayv1.UploadRecordingChunkRequest{
		SessionId: sessionID.String(), Seq: int32(seq), Hash: hash, Gz: gz, //nolint:gosec // seq is bounded by the session's chunk count
	}))
	return err
}

// FinishRecording closes a recording with the totals of its chunks.
func (c *tunnelClient) FinishRecording(ctx context.Context, m recorder.Manifest) error {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	_, err := c.conn.Load().rpc.FinishRecording(ctx, connect.NewRequest(&gatewayv1.FinishRecordingRequest{
		SessionId: m.SessionID.String(), Chunks: int32(m.Chunks), Bytes: m.Bytes, FinalHash: m.FinalHash, //nolint:gosec // chunks is bounded like seq
	}))
	return err
}

// RequestApproval asks the approvers to allow a command; the decision comes as
// a hint on the stream or from GetApproval.
func (c *tunnelClient) RequestApproval(ctx context.Context, r approvalRequest) (approvalTicket, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.RequestApproval(ctx, connect.NewRequest(&gatewayv1.RequestApprovalRequest{
		UserId: r.UserID.String(), ResourceId: r.ResourceID.String(), AgentRunId: idString(r.AgentRunID), Command: r.Command,
		Classes: r.Classes, Reasons: r.Reasons,
	}))
	if err != nil {
		return approvalTicket{}, err
	}
	m := resp.Msg
	return approvalTicket{ID: m.GetApprovalId(), URL: m.GetUrl(), Status: m.GetStatus(), ExpiresAt: m.GetExpiresAt().AsTime()}, nil
}

// RecordDenial reports a policy denial of agent run runID at once; the
// server counts it toward the run's pause and answers whether it paused.
func (c *tunnelClient) RecordDenial(ctx context.Context, runID uuid.UUID, resource, command string, classes, reasons []string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.RecordDenial(ctx, connect.NewRequest(&gatewayv1.RecordDenialRequest{
		RunId: runID.String(), Resource: resource, Command: command, Classes: classes, Reasons: reasons,
	}))
	if err != nil {
		return false, err
	}
	return resp.Msg.GetPaused(), nil
}

// GetApproval returns the status of approval id: pending, approved, denied, expired or canceled.
func (c *tunnelClient) GetApproval(ctx context.Context, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	resp, err := c.conn.Load().rpc.GetApproval(ctx, connect.NewRequest(&gatewayv1.GetApprovalRequest{ApprovalId: id}))
	if err != nil {
		return "", err
	}
	return resp.Msg.GetStatus(), nil
}
