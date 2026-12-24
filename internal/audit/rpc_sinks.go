package audit

import (
	"context"
	"encoding/json"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/rpcid"
)

// SinkHandler serves AuditSinkService; owner and admin only.
type SinkHandler struct {
	werbotv1connect.UnimplementedAuditSinkServiceHandler
	sinks *Sinks
}

// NewSinkHandler returns the Connect handler for AuditSinkService.
func NewSinkHandler(s *Sinks) *SinkHandler { return &SinkHandler{sinks: s} }

func sinkManager(ctx context.Context) (principal.Principal, error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	return p, apperr.ToConnect(err)
}

// List returns the organization's sinks by name.
func (h *SinkHandler) List(ctx context.Context, _ *connect.Request[werbotv1.AuditSinkServiceListRequest]) (*connect.Response[werbotv1.AuditSinkServiceListResponse], error) {
	p, err := sinkManager(ctx)
	if err != nil {
		return nil, err
	}
	ss, err := h.sinks.List(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.AuditSinkServiceListResponse{}
	for _, s := range ss {
		res.Sinks = append(res.Sinks, sinkToProto(sinkFor(p, s)))
	}
	return connect.NewResponse(res), nil
}

// Create stores a new sink; a generated webhook secret is returned once.
func (h *SinkHandler) Create(ctx context.Context, req *connect.Request[werbotv1.AuditSinkServiceCreateRequest]) (*connect.Response[werbotv1.AuditSinkServiceCreateResponse], error) {
	p, err := sinkManager(ctx)
	if err != nil {
		return nil, err
	}
	s, secret, err := h.sinks.Create(ctx, p, sinkFromProto(req.Msg.GetSink()), req.Msg.GetSecret())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.AuditSinkServiceCreateResponse{Sink: sinkToProto(s), Secret: secret}), nil
}

// Update replaces a sink; an empty secret keeps the stored one.
func (h *SinkHandler) Update(ctx context.Context, req *connect.Request[werbotv1.AuditSinkServiceUpdateRequest]) (*connect.Response[werbotv1.AuditSinkServiceUpdateResponse], error) {
	p, err := sinkManager(ctx)
	if err != nil {
		return nil, err
	}
	in := sinkFromProto(req.Msg.GetSink())
	if in.ID, err = sinkID(req.Msg.GetSink().GetId()); err != nil {
		return nil, apperr.ToConnect(err)
	}
	s, err := h.sinks.Update(ctx, p, in, req.Msg.GetSecret())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.AuditSinkServiceUpdateResponse{Sink: sinkToProto(s)}), nil
}

// Delete removes a sink.
func (h *SinkHandler) Delete(ctx context.Context, req *connect.Request[werbotv1.AuditSinkServiceDeleteRequest]) (*connect.Response[werbotv1.AuditSinkServiceDeleteResponse], error) {
	p, err := sinkManager(ctx)
	if err != nil {
		return nil, err
	}
	id, err := sinkID(req.Msg.GetId())
	if err == nil {
		err = h.sinks.Delete(ctx, p, id)
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.AuditSinkServiceDeleteResponse{}), nil
}

// Test delivers one audit.test event; a failed delivery is in the answer.
func (h *SinkHandler) Test(ctx context.Context, req *connect.Request[werbotv1.AuditSinkServiceTestRequest]) (*connect.Response[werbotv1.AuditSinkServiceTestResponse], error) {
	p, err := sinkManager(ctx)
	if err != nil {
		return nil, err
	}
	id, err := sinkID(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	failure, err := h.sinks.Test(ctx, p, id)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.AuditSinkServiceTestResponse{Delivered: failure == "", Error: failure}), nil
}

// Reset moves the sink's cursors back to from.
func (h *SinkHandler) Reset(ctx context.Context, req *connect.Request[werbotv1.AuditSinkServiceResetRequest]) (*connect.Response[werbotv1.AuditSinkServiceResetResponse], error) {
	p, err := sinkManager(ctx)
	if err != nil {
		return nil, err
	}
	id, err := sinkID(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	from, err := rpcid.OptionalTime(req.Msg.GetFrom())
	if err == nil && from == nil {
		err = invalid("from is required")
	}
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	s, err := h.sinks.Reset(ctx, p, id, *from)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.AuditSinkServiceResetResponse{Sink: sinkToProto(s)}), nil
}

// ListSinkKinds lists every registered sink kind by kind.
func (h *SinkHandler) ListSinkKinds(ctx context.Context, _ *connect.Request[werbotv1.AuditSinkServiceListSinkKindsRequest]) (*connect.Response[werbotv1.AuditSinkServiceListSinkKindsResponse], error) {
	if _, err := sinkManager(ctx); err != nil {
		return nil, err
	}
	res := &werbotv1.AuditSinkServiceListSinkKindsResponse{}
	for _, k := range h.sinks.ListSinkKinds() {
		res.Kinds = append(res.Kinds, &werbotv1.AuditSinkKind{Kind: k.Kind, Formats: k.Formats, Feature: string(k.Feature)})
	}
	return connect.NewResponse(res), nil
}

func sinkID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, invalid("invalid sink id")
	}
	return id, nil
}

// sinkFromProto is the request's sink without its id and output fields.
func sinkFromProto(m *werbotv1.AuditSink) Sink {
	c := m.GetConfig()
	return Sink{Name: m.GetName(), Kind: m.GetKind(), Format: m.GetFormat(), Categories: m.GetCategories(), Enabled: m.GetEnabled(),
		Config:     export.Config{URL: c.GetUrl(), Address: c.GetAddress(), TLS: c.GetTls(), CAPEM: c.GetCaPem(), MaxOctets: int(c.GetMaxOctets())},
		ConfigJSON: json.RawMessage(m.GetConfigJson())}
}

// sinkToProto is s with has_secret, never a secret; config_json only for a
// module kind.
func sinkToProto(s Sink) *werbotv1.AuditSink {
	return &werbotv1.AuditSink{Id: s.ID.String(), Name: s.Name, Kind: s.Kind, Format: s.Format, Categories: s.Categories,
		Config: &werbotv1.AuditSinkConfig{Url: s.Config.URL, Address: s.Config.Address, Tls: s.Config.TLS, CaPem: s.Config.CAPEM,
			MaxOctets: int32(s.Config.MaxOctets)}, //nolint:gosec // bounded by the proto rule
		ConfigJson: string(s.ConfigJSON), Enabled: s.Enabled, HasSecret: s.HasSecret, LastSuccessAt: timestamp(s.LastSuccessAt), LastError: s.LastError,
		FailingSince: timestamp(s.FailingSince), LagSeconds: s.LagSeconds, CreatedAt: timestamppb.New(s.CreatedAt)}
}

func timestamp(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}
