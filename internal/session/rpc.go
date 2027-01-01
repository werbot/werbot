package session

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rpcid"
	"github.com/werbot/werbot/internal/platform/supportview"
)

// SessionHandler serves SessionService.
type SessionHandler struct { //nolint:revive // name fixed by the stage contract
	werbotv1connect.UnimplementedSessionServiceHandler
	svc *Service
	rec *Recordings
	// Moderation answers ModerateSession's check; nil: no session is moderated.
	Moderation ModerationCheck
	// ReplicaID is this server replica, the first target of a moderate ticket.
	ReplicaID func() uuid.UUID
}

// ModerationCheck reports whether the session sessionID of orgID is
// moderated and whether userID may moderate it. An error is a failed check
// (the caller refuses), never an answer.
type ModerationCheck func(ctx context.Context, orgID, sessionID, userID uuid.UUID) (moderated, allowed bool, err error)

var (
	errNotModerated   = fmt.Errorf("session is not moderated: %w", apperr.ErrFailedPrecondition)
	errCannotModerate = fmt.Errorf("you cannot moderate this session: %w", apperr.ErrPermissionDenied)
)

// NewSessionHandler returns the Connect handler for SessionService.
func NewSessionHandler(svc *Service, rec *Recordings) *SessionHandler {
	return &SessionHandler{svc: svc, rec: rec}
}

// ListSessions returns one page of visible sessions.
func (h *SessionHandler) ListSessions(ctx context.Context, req *connect.Request[werbotv1.ListSessionsRequest]) (*connect.Response[werbotv1.ListSessionsResponse], error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	f, err := listFilter(req.Msg)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	page, err := h.svc.ListSessionsPage(ctx, p, f)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListSessionsResponse{NextPage: int32(page.Next), Total: int32(page.Total), GatewayAway: int32(page.GatewayAway)} //nolint:gosec // a page number and row counts
	for _, s := range page.Sessions {
		res.Sessions = append(res.Sessions, protoFor(p, s))
	}
	return connect.NewResponse(res), nil
}

// listFilter is the filter m asks for; a malformed id or time is apperr.ErrInvalidArgument.
func listFilter(m *werbotv1.ListSessionsRequest) (f ListFilter, err error) {
	f = ListFilter{Page: int(m.GetPage()), PageSize: int(m.GetPageSize())}
	switch m.GetStatus() {
	case werbotv1.SessionStatus_SESSION_STATUS_ACTIVE:
		f.Status = "active"
	case werbotv1.SessionStatus_SESSION_STATUS_ENDED:
		f.Status = "ended"
	}
	if f.UserID, err = optionalID(m.GetUserId()); err != nil {
		return f, err
	}
	if f.ResourceID, err = optionalID(m.GetResourceId()); err != nil {
		return f, err
	}
	if f.ParentID, err = optionalID(m.GetParentId()); err != nil {
		return f, err
	}
	if f.From, err = rpcid.OptionalTime(m.GetFrom()); err != nil {
		return f, err
	}
	f.To, err = rpcid.OptionalTime(m.GetTo())
	return f, err
}

// GetSession returns one session.
func (h *SessionHandler) GetSession(ctx context.Context, req *connect.Request[werbotv1.SessionServiceGetSessionRequest]) (*connect.Response[werbotv1.SessionServiceGetSessionResponse], error) {
	p, id, err := h.authID(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	s, err := h.svc.GetSession(ctx, p, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.SessionServiceGetSessionResponse{Session: protoFor(p, s)}), nil
}

// VerifyRecording re-checks the recording of a session the caller may see.
func (h *SessionHandler) VerifyRecording(ctx context.Context, req *connect.Request[werbotv1.VerifyRecordingRequest]) (*connect.Response[werbotv1.VerifyRecordingResponse], error) {
	p, id, err := h.authID(ctx, req.Msg.GetSessionId())
	if err != nil {
		return nil, err
	}
	s, err := h.svc.GetSession(ctx, p, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	v, err := h.rec.Verify(ctx, p, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.VerifyRecordingResponse{Verified: v.Verified, Reason: v.Reason, EndUnknown: s.EndUnknown}), nil
}

// TerminateSession asks the gateway serving a session to end it and answers whether it has.
func (h *SessionHandler) TerminateSession(ctx context.Context, req *connect.Request[werbotv1.TerminateSessionRequest]) (*connect.Response[werbotv1.TerminateSessionResponse], error) {
	p, id, err := h.authID(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if err := h.svc.TerminateSession(ctx, p, id, req.Msg.GetReason()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	outcome := werbotv1.TerminateOutcome_TERMINATE_OUTCOME_PENDING
	if h.svc.Confirmed(ctx, p.OrgID, id) {
		outcome = werbotv1.TerminateOutcome_TERMINATE_OUTCOME_ENDED
	}
	return connect.NewResponse(&werbotv1.TerminateSessionResponse{Outcome: outcome}), nil
}

// ModerateSession issues a moderate ticket of a live session the caller may
// moderate; the fresh MFA is the interceptor's. The join is audited by the
// module when the stream connects, not here.
func (h *SessionHandler) ModerateSession(ctx context.Context, req *connect.Request[werbotv1.ModerateSessionRequest]) (*connect.Response[werbotv1.ModerateSessionResponse], error) {
	p, id, err := h.authID(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if p.IsAgent() {
		return nil, apperr.ToConnect(errAgentTicket)
	}
	if err := h.mayModerate(ctx, p, id); err != nil {
		return nil, apperr.ToConnect(err)
	}
	tk, err := h.svc.CreateModerateTicket(ctx, p, id, h.ReplicaID())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.ModerateSessionResponse{TicketId: tk.ID.String()}), nil
}

// mayModerate refuses a session that is not moderated (or every session
// without a check) and a caller who may not moderate it; a failed check is
// its error.
func (h *SessionHandler) mayModerate(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	if h.Moderation == nil {
		return errNotModerated
	}
	moderated, allowed, err := h.Moderation(ctx, p.OrgID, id, p.UserID)
	switch {
	case err != nil:
		return err
	case !moderated:
		return errNotModerated
	case !allowed:
		return errCannotModerate
	}
	return nil
}

// authID authenticates and parses the session id.
func (h *SessionHandler) authID(ctx context.Context, raw string) (principal.Principal, uuid.UUID, error) {
	p, err := principal.Require(ctx)
	if err != nil {
		return p, uuid.Nil, apperr.ToConnect(err)
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return p, uuid.Nil, apperr.ToConnect(fmt.Errorf("invalid session id %q: %w", raw, apperr.ErrInvalidArgument))
	}
	return p, id, nil
}

func optionalID(s string) (*uuid.UUID, error) {
	if s == "" {
		return nil, nil //nolint:nilnil // no filter
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("invalid id %q: %w", s, apperr.ErrInvalidArgument)
	}
	return &id, nil
}

func idString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// protoFor is s as p reads it: support gets the command only of a session of its
// present access.
func protoFor(p principal.Principal, s Summary) *werbotv1.Session {
	out := toProto(s)
	if out.Command != "" && supportview.Hides(p, s.UserID, s.SupportRequestID) {
		out.Command, out.TextHidden = "", true
	}
	return out
}

func toProto(s Summary) *werbotv1.Session {
	out := &werbotv1.Session{
		Id: s.ID.String(), UserId: idString(s.UserID), UserLogin: s.UserLogin,
		ResourceId: idString(s.ResourceID), ResourceName: s.ResourceName, GatewayId: idString(s.GatewayID), ParentId: idString(s.ParentID),
		ClientIp: s.ClientIP.String(), StartedAt: timestamppb.New(s.StartedAt), EndReason: s.EndReason,
		Kind: s.Kind, Target: s.Target, Command: s.Command, Front: s.Front, Live: s.Live, Classes: s.Classes, Paths: s.Paths, BytesUp: s.BytesUp, BytesDown: s.BytesDown,
		DatagramsUp: s.DatagramsUp, DatagramsDown: s.DatagramsDown, Queries: s.Queries, RecordFormat: s.RecordFormat,
		Recording:        &werbotv1.Recording{Chunks: int32(s.Chunks), Bytes: s.Bytes, Finished: s.Finished, Incomplete: s.Incomplete, EndUnknown: s.EndUnknown}, //nolint:gosec // chunk count is small
		SupportRequestId: idString(s.SupportRequestID), GatewayAway: s.GatewayAway, EndRequested: s.EndRequested,
	}
	if s.EndedAt != nil {
		out.EndedAt = timestamppb.New(*s.EndedAt)
	}
	return out
}
