package tunnel

import (
	"context"
	"io"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// brokenUsers answers every question with *err.
type brokenUsers struct {
	Users
	err *error
}

func (u brokenUsers) ByFingerprint(context.Context, uuid.UUID, string) (User, error) {
	return User{}, *u.err
}

func (u brokenUsers) ByCert(context.Context, uuid.UUID, sshca.Identity) (User, error) {
	return User{}, *u.err
}

func (u brokenUsers) ByWebTicket(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (User, WebTicket, error) {
	return User{}, WebTicket{}, *u.err
}

// TestSignInNotRead: while the server cannot read who signs in at a gateway, it names nobody
// and answers Unavailable, which a gateway does not take for a refused key; a refusal stays one.
func TestSignInNotRead(t *testing.T) {
	var err error
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.Users = brokenUsers{d.Users, &err} })
	g := b.instance(t, b.org, uuid.New())
	for name, req := range map[string]*gatewayv1.AuthenticateUserRequest{
		"key":         {By: &gatewayv1.AuthenticateUserRequest_FingerprintSha256{FingerprintSha256: "SHA256:abc"}},
		"certificate": {By: &gatewayv1.AuthenticateUserRequest_Cert{Cert: &gatewayv1.CertIdentity{UserId: uuid.NewString(), CliSessionId: uuid.NewString(), Login: "alice"}}},
		"web ticket":  {By: &gatewayv1.AuthenticateUserRequest_WebTicket{WebTicket: uuid.NewString()}},
	} {
		req.ClientIp = "203.0.113.7"
		for cause, want := range map[error]connect.Code{
			io.ErrUnexpectedEOF: connect.CodeUnavailable, &pgconn.PgError{Code: "57014"}: connect.CodeUnavailable,
			apperr.ErrNotFound: connect.CodeNotFound, apperr.ErrPermissionDenied: connect.CodePermissionDenied, apperr.ErrUnauthenticated: connect.CodeUnauthenticated,
		} {
			err = cause
			res, got := g.client.AuthenticateUser(t.Context(), connect.NewRequest(req))
			require.Error(t, got, "%s: %v", name, cause)
			assert.Nil(t, res)
			assert.Equal(t, want, connect.CodeOf(got), "%s: %v", name, cause)
		}
	}
}
