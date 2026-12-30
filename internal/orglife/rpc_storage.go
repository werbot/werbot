package orglife

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// StorageHandler implements werbotv1connect.OrgStorageServiceHandler.
type StorageHandler struct{ svc *Storage }

// NewStorageHandler returns the Connect handler of s.
func NewStorageHandler(s *Storage) *StorageHandler { return &StorageHandler{svc: s} }

// GetStorage returns the own bucket of the organization, without its secret.
func (h *StorageHandler) GetStorage(ctx context.Context, _ *connect.Request[werbotv1.GetStorageRequest]) (*connect.Response[werbotv1.GetStorageResponse], error) {
	in, left, err := h.svc.Get(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.GetStorageResponse{RecordingsLeft: left}
	if in != nil {
		res.Storage = storageToProto(*in)
	}
	return connect.NewResponse(res), nil
}

// SetStorage checks and saves the own bucket.
func (h *StorageHandler) SetStorage(ctx context.Context, req *connect.Request[werbotv1.SetStorageRequest]) (*connect.Response[werbotv1.SetStorageResponse], error) {
	in := StorageSettings{Endpoint: req.Msg.GetEndpoint(), Bucket: req.Msg.GetBucket(), Prefix: req.Msg.GetPrefix(),
		Region: req.Msg.GetRegion(), AccessKey: req.Msg.GetAccessKey()}
	out, err := h.svc.Set(ctx, in, req.Msg.GetSecretAccessKey())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.SetStorageResponse{Storage: storageToProto(out.Settings), RecordingsLeft: out.Left,
		TestObjectLeft: out.TestObjectLeft}), nil
}

// DeleteStorage removes the settings.
func (h *StorageHandler) DeleteStorage(ctx context.Context, _ *connect.Request[werbotv1.DeleteStorageRequest]) (*connect.Response[werbotv1.DeleteStorageResponse], error) {
	left, err := h.svc.Delete(ctx)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteStorageResponse{RecordingsLeft: left}), nil
}

func storageToProto(s StorageSettings) *werbotv1.OrgStorage {
	return &werbotv1.OrgStorage{Endpoint: s.Endpoint, Bucket: s.Bucket, Prefix: s.Prefix, Region: s.Region, AccessKey: s.AccessKey,
		VerifiedAt: timestamppb.New(s.VerifiedAt), UpdatedAt: timestamppb.New(s.UpdatedAt)}
}
