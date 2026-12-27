package tunnel

import (
	"cmp"
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// UploadRecordingChunk stores one recording chunk of a session served by the
// calling instance; org and instance come from the certificate.
func (h *Handler) UploadRecordingChunk(ctx context.Context, req *connect.Request[gatewayv1.UploadRecordingChunkRequest]) (*connect.Response[gatewayv1.UploadRecordingChunkResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID(req.Msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.d.Recordings.IngestChunk(ctx, g.OrgID, g.InstanceID, id, int(m.GetSeq()), m.GetHash(), m.GetGz()); err != nil {
		return nil, h.fail(ctx, "upload recording chunk", err)
	}
	return connect.NewResponse(&gatewayv1.UploadRecordingChunkResponse{}), nil
}

// FinishRecording closes the recording of a session served by the calling instance.
func (h *Handler) FinishRecording(ctx context.Context, req *connect.Request[gatewayv1.FinishRecordingRequest]) (*connect.Response[gatewayv1.FinishRecordingResponse], error) {
	g, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	id, err := parseID(req.Msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.d.Recordings.FinishRecording(ctx, g.OrgID, g.InstanceID, id, int(m.GetChunks()), m.GetBytes(), m.GetFinalHash()); err != nil {
		return nil, h.fail(ctx, "finish recording", err)
	}
	return connect.NewResponse(&gatewayv1.FinishRecordingResponse{}), nil
}

// record records session s and begins its recording.
func (h *Handler) record(ctx context.Context, g Gateway, s SessionStart) (*gatewayv1.StartSessionResponse, error) {
	var left time.Duration
	s.AccessLeft = &left
	id, err := h.d.Sessions.Start(ctx, s)
	if err != nil {
		if errors.Is(err, apperr.ErrFailedPrecondition) { // e.g. an old gateway on host_cert_required: its user sees only a denial
			h.log.WarnContext(ctx, "tunnel: start session refused", "instance_id", g.InstanceID, "resource_id", s.ResourceID, "error", err)
		}
		return nil, h.fail(ctx, "start session", err)
	}
	if err := cmp.Or(h.d.Recordings.Begin(ctx, g.OrgID, id), ctx.Err()); err != nil { // a gateway that went gets no answer
		return nil, h.unrecorded(ctx, g, id, err)
	}
	res := &gatewayv1.StartSessionResponse{SessionId: id.String()}
	if left > 0 {
		res.AccessLeft = durationpb.New(left)
	}
	return res, nil
}
