package tunnel

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// SecretStores serves the login material of the secret stores offered to a
// gateway's pool. A store of another pool or organization, and an unknown
// one, is apperr.ErrNotFound.
type SecretStores interface {
	// AuthSecret is the stored secret of store storeID (vault: the
	// secret_id of approle or the token of token); a store whose method
	// takes another material is apperr.ErrFailedPrecondition.
	AuthSecret(ctx context.Context, gw Gateway, storeID uuid.UUID) (string, error)
	// WorkloadJWT is a workload JWT of gw for store storeID whose method logs
	// in with a JWT, and when it expires; another material is
	// apperr.ErrFailedPrecondition.
	WorkloadJWT(ctx context.Context, gw Gateway, storeID uuid.UUID) (string, time.Time, error)
	// WorkloadCert is a PEM client certificate of gw signed by the
	// organization's workload CA for the P-256 key of csrDER, and when it
	// expires, for store storeID whose method logs in with a certificate.
	WorkloadCert(ctx context.Context, gw Gateway, storeID uuid.UUID, csrDER []byte) ([]byte, time.Time, error)
}

// SecretFetch is one credential reference a session resolved; Error is ""
// for a fetched value, else the refusal text; VersionID and Refetch as in
// session.SecretFetch. Like session.SecretFetch it
// aliases an unnamed struct, so a SessionResult converts to session.Result.
type SecretFetch = struct {
	Store, Mount, Path string
	Version            int32
	Error              string
	VersionID          string
	Refetch            bool
}

// GetSecretStoreAuth returns the login secret of an approle or token store
// offered to the caller's pool.
func (h *Handler) GetSecretStoreAuth(ctx context.Context, req *connect.Request[gatewayv1.GetSecretStoreAuthRequest]) (*connect.Response[gatewayv1.GetSecretStoreAuthResponse], error) {
	g, id, err := h.storeCaller(ctx, req.Msg.GetStoreId())
	if err != nil {
		return nil, err
	}
	secret, err := h.d.SecretStores.AuthSecret(ctx, g, id)
	if err != nil {
		return nil, h.fail(ctx, "secret store auth", err)
	}
	return connect.NewResponse(&gatewayv1.GetSecretStoreAuthResponse{Secret: secret}), nil
}

// IssueWorkloadJWT returns a workload JWT of the caller for a jwt store
// offered to its pool.
func (h *Handler) IssueWorkloadJWT(ctx context.Context, req *connect.Request[gatewayv1.IssueWorkloadJWTRequest]) (*connect.Response[gatewayv1.IssueWorkloadJWTResponse], error) {
	g, id, err := h.storeCaller(ctx, req.Msg.GetStoreId())
	if err != nil {
		return nil, err
	}
	jwt, exp, err := h.d.SecretStores.WorkloadJWT(ctx, g, id)
	if err != nil {
		return nil, h.fail(ctx, "issue workload jwt", err)
	}
	return connect.NewResponse(&gatewayv1.IssueWorkloadJWTResponse{Jwt: jwt, ExpiresAt: timestamppb.New(exp)}), nil
}

// IssueWorkloadCert returns a client certificate of the caller for a store
// offered to its pool whose method logs in with a certificate.
func (h *Handler) IssueWorkloadCert(ctx context.Context, req *connect.Request[gatewayv1.IssueWorkloadCertRequest]) (*connect.Response[gatewayv1.IssueWorkloadCertResponse], error) {
	g, id, err := h.storeCaller(ctx, req.Msg.GetStoreId())
	if err != nil {
		return nil, err
	}
	cert, exp, err := h.d.SecretStores.WorkloadCert(ctx, g, id, req.Msg.GetCsrDer())
	if err != nil {
		return nil, h.fail(ctx, "issue workload cert", err)
	}
	return connect.NewResponse(&gatewayv1.IssueWorkloadCertResponse{CertPem: cert, ExpiresAt: timestamppb.New(exp)}), nil
}

// storeCaller is the caller and the store id of a secret store request.
func (h *Handler) storeCaller(ctx context.Context, storeID string) (Gateway, uuid.UUID, error) {
	g, err := caller(ctx)
	if err != nil {
		return Gateway{}, uuid.Nil, err
	}
	if h.d.SecretStores == nil {
		return Gateway{}, uuid.Nil, connect.NewError(connect.CodeUnimplemented, errors.New("secret stores are not served"))
	}
	id, err := parseID(storeID, "store_id")
	return g, id, err
}

// secretFetchesOf are the fetches of an EndSession; the request rules bound them.
func secretFetchesOf(fs []*gatewayv1.SecretFetch) []SecretFetch {
	var out []SecretFetch
	for _, f := range fs {
		out = append(out, SecretFetch{Store: f.GetStore(), Mount: f.GetMount(), Path: f.GetPath(), Version: f.GetVersion(),
			Error: f.GetError(), VersionID: f.GetVersionId(), Refetch: f.GetRefetch()})
	}
	return out
}
