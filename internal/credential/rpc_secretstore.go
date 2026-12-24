package credential

import (
	"context"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/supportview"
)

// SecretStoreHandler serves SecretStoreService; owner and admin only.
type SecretStoreHandler struct {
	werbotv1connect.UnimplementedSecretStoreServiceHandler
	s *Service
}

// NewSecretStoreHandler returns the Connect handler for SecretStoreService.
func NewSecretStoreHandler(s *Service) *SecretStoreHandler { return &SecretStoreHandler{s: s} }

// storeManager authorizes owner and admin; the domain trusts the principal
// it gets, so every method calls this first.
func storeManager(ctx context.Context) (principal.Principal, error) {
	p, err := principal.RequireRole(ctx, principal.RoleOwner, principal.RoleAdmin)
	return p, apperr.ToConnect(err)
}

// ListSecretStores returns the organization's stores by name.
func (h *SecretStoreHandler) ListSecretStores(ctx context.Context, _ *connect.Request[werbotv1.ListSecretStoresRequest]) (*connect.Response[werbotv1.ListSecretStoresResponse], error) {
	p, err := storeManager(ctx)
	if err != nil {
		return nil, err
	}
	ss, err := h.s.ListSecretStores(ctx, p)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	res := &werbotv1.ListSecretStoresResponse{}
	for _, s := range ss {
		if p.SupportRequestID != nil { // the path of the address may hold a key, and the PEM text too
			s.Address, s.CAPEM = supportview.Address(s.Address), supportview.Certificates(s.CAPEM)
			for k, v := range s.AuthConfig {
				s.AuthConfig[k] = supportview.CutURL(v)
			}
		}
		res.Stores = append(res.Stores, storeToProto(s))
	}
	return connect.NewResponse(res), nil
}

// CreateSecretStore stores a new store; its auth secret is sealed.
func (h *SecretStoreHandler) CreateSecretStore(ctx context.Context, req *connect.Request[werbotv1.CreateSecretStoreRequest]) (*connect.Response[werbotv1.CreateSecretStoreResponse], error) {
	p, err := storeManager(ctx)
	if err != nil {
		return nil, err
	}
	in, err := storeInput(req.Msg)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	in.Kind, in.Name = req.Msg.GetKind(), req.Msg.GetName()
	s, err := h.s.CreateSecretStore(ctx, p, in)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.CreateSecretStoreResponse{Store: storeToProto(s)}), nil
}

// UpdateSecretStore replaces a store; an empty auth secret keeps the stored one.
func (h *SecretStoreHandler) UpdateSecretStore(ctx context.Context, req *connect.Request[werbotv1.UpdateSecretStoreRequest]) (*connect.Response[werbotv1.UpdateSecretStoreResponse], error) {
	p, err := storeManager(ctx)
	if err != nil {
		return nil, err
	}
	id, err := storeID(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	in, err := storeInput(req.Msg)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	s, err := h.s.UpdateSecretStore(ctx, p, id, in)
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.UpdateSecretStoreResponse{Store: storeToProto(s)}), nil
}

// DeleteSecretStore removes a store no credential refers to.
func (h *SecretStoreHandler) DeleteSecretStore(ctx context.Context, req *connect.Request[werbotv1.DeleteSecretStoreRequest]) (*connect.Response[werbotv1.DeleteSecretStoreResponse], error) {
	p, err := storeManager(ctx)
	if err != nil {
		return nil, err
	}
	id, err := storeID(req.Msg.GetId())
	if err != nil {
		return nil, apperr.ToConnect(err)
	}
	if err := h.s.DeleteSecretStore(ctx, p, id); err != nil {
		return nil, apperr.ToConnect(err)
	}
	return connect.NewResponse(&werbotv1.DeleteSecretStoreResponse{}), nil
}

func storeID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, invalid("invalid secret store id")
	}
	return id, nil
}

// storeRequest is the store part of CreateSecretStoreRequest and
// UpdateSecretStoreRequest.
type storeRequest interface {
	GetAddress() string
	GetNamespace() string
	GetCaPem() string
	GetKvMounts() map[string]int32
	GetAuthMethod() string
	GetAuthConfig() map[string]string
	GetAuthSecret() string
	GetPoolIds() []string
}

// storeInput is the request's store without its name; the domain validates it.
func storeInput(m storeRequest) (SecretStoreInput, error) {
	in := SecretStoreInput{Address: m.GetAddress(), Namespace: m.GetNamespace(), CAPEM: m.GetCaPem(), AuthMethod: m.GetAuthMethod(),
		AuthSecret: m.GetAuthSecret(), AuthConfig: m.GetAuthConfig(), KVMounts: make(map[string]int, len(m.GetKvMounts())),
		PoolIDs: make([]uuid.UUID, len(m.GetPoolIds()))}
	for mount, v := range m.GetKvMounts() {
		in.KVMounts[mount] = int(v)
	}
	for i, s := range m.GetPoolIds() {
		id, err := uuid.Parse(s)
		if err != nil {
			return SecretStoreInput{}, invalid("pool_ids must be UUIDs")
		}
		in.PoolIDs[i] = id
	}
	return in, nil
}

// storeToProto is s with has_auth_secret, never the auth secret.
func storeToProto(s SecretStore) *werbotv1.SecretStore {
	out := &werbotv1.SecretStore{Id: s.ID.String(), Name: s.Name, Kind: s.Kind, Address: s.Address, Namespace: s.Namespace,
		CaPem: s.CAPEM, KvMounts: make(map[string]int32, len(s.KVMounts)), AuthMethod: s.AuthMethod, AuthConfig: s.AuthConfig,
		HasAuthSecret: s.HasAuthSecret, PoolIds: make([]string, len(s.PoolIDs)), CreatedAt: timestamppb.New(s.CreatedAt)}
	for mount, v := range s.KVMounts {
		out.KvMounts[mount] = int32(v) //nolint:gosec // 1 or 2: a domain check
	}
	for i, id := range s.PoolIDs {
		out.PoolIds[i] = id.String()
	}
	return out
}
