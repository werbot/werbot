package inventory_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// hostRPCSetup serves HostService as serve does, except the principal comes
// from the X-Test-Role header instead of a session cookie; no header, no
// principal.
func hostRPCSetup(t *testing.T) (hostEnv, map[string]werbotv1connect.HostServiceClient) {
	t.Helper()
	e := setupHosts(t)
	member := e.member(t)
	mux := http.NewServeMux()
	mux.Handle(werbotv1connect.NewHostServiceHandler(inventory.NewHostRPC(e.hosts), connect.WithInterceptors(validate.NewInterceptor())))
	asPrincipal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Test-Role") {
		case "owner":
			r = r.WithContext(principal.With(r.Context(), e.ownerP()))
		case "member":
			r = r.WithContext(principal.With(r.Context(), member))
		}
		mux.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(clientip.Middleware(nil)(asPrincipal))
	t.Cleanup(srv.Close)
	clients := map[string]werbotv1connect.HostServiceClient{}
	for _, role := range []string{"", "owner", "member"} {
		clients[role] = werbotv1connect.NewHostServiceClient(srv.Client(), srv.URL,
			connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
				return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
					if role != "" {
						req.Header().Set("X-Test-Role", role)
					}
					return next(ctx, req)
				}
			})))
	}
	return e, clients
}

// enrollReq is a signed Enroll request of a new host key.
func hostEnrollReq(t *testing.T, token string, s ssh.Signer, principals ...string) *werbotv1.HostServiceEnrollRequest {
	t.Helper()
	sig, err := s.Sign(rand.Reader, sshca.EnrollPayload(token, "web-1.example", principals, s.PublicKey()))
	require.NoError(t, err)
	return &werbotv1.HostServiceEnrollRequest{Token: token, Hostname: "web-1.example", Principals: principals,
		HostKeys: []string{keyLine(s.PublicKey())}, Signature: ssh.Marshal(sig)}
}

func parseHostCert(t *testing.T, line string) *ssh.Certificate {
	t.Helper()
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	require.NoError(t, err)
	c, ok := k.(*ssh.Certificate)
	require.True(t, ok)
	return c
}

func TestHostServiceRPC(t *testing.T) {
	e, c := hostRPCSetup(t)
	ctx := context.Background()
	pub, owner, member := c[""], c["owner"], c["member"]

	tok, err := owner.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "ci",
		Labels: map[string]string{"env": "prod"}}))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), tok.Msg.GetExpiresAt().AsTime(), time.Minute, "unset expires_in: 24h")
	raw := tok.Msg.GetToken()

	s := newSigner(t)
	en, err := pub.Enroll(ctx, connect.NewRequest(hostEnrollReq(t, raw, s, "127.0.0.1", "web-1")))
	require.NoError(t, err, "Enroll needs no principal")
	cert := parseHostCert(t, en.Msg.GetHostCertificates()[0])
	assert.Equal(t, s.PublicKey().Marshal(), cert.Key.Marshal())
	assert.Equal(t, []string{keyLine(e.ca.target.PublicKey())}, en.Msg.GetTargetCaKeys())
	assert.Equal(t, []string{keyLine(e.ca.host.PublicKey())}, en.Msg.GetHostCaKeys())
	assert.Empty(t, en.Msg.GetResourceId())
	id := en.Msg.GetHostId()
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host.enroll' AND target_id = $1 AND data->>'client_ip' = '127.0.0.1'", id),
		"the client IP is the caller's")

	begin, err := pub.BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: id}))
	require.NoError(t, err, "BeginRenew needs no principal")
	nonce := begin.Msg.GetNonce()
	rn, err := pub.Renew(ctx, connect.NewRequest(&werbotv1.HostServiceRenewRequest{HostId: id, Nonce: nonce,
		Signature: renewSig(t, s, uuid.MustParse(id), nonce), HostKey: keyLine(s.PublicKey())}))
	require.NoError(t, err, "Renew needs no principal")
	assert.Equal(t, cert.Serial, parseHostCert(t, rn.Msg.GetHostCertificates()[0]).Serial)
	assert.Len(t, rn.Msg.GetTargetCaKeys(), 1)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'host.renew' AND target_id = $1 AND host(ip) = '127.0.0.1'", id),
		"the renewal is audited with the caller's IP")

	_, err = pub.ListHosts(ctx, connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "ListHosts without principal")
	_, err = member.ListHosts(ctx, connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "member")
	hosts, err := owner.ListHosts(ctx, connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	require.NoError(t, err)
	require.Len(t, hosts.Msg.GetHosts(), 1)
	h := hosts.Msg.GetHosts()[0]
	assert.Equal(t, id, h.GetId())
	assert.Equal(t, []string{"127.0.0.1", "web-1"}, h.GetPrincipals())
	assert.Equal(t, cert.Serial, h.GetCertSerial())
	assert.Equal(t, ssh.FingerprintSHA256(s.PublicKey()), h.GetHostKeyFingerprint())
	assert.EqualValues(t, 1, h.GetCaGeneration())
	assert.Nil(t, h.GetRevokedAt())

	toks, err := owner.ListJoinTokens(ctx, connect.NewRequest(&werbotv1.HostServiceListJoinTokensRequest{}))
	require.NoError(t, err)
	require.Len(t, toks.Msg.GetTokens(), 1)
	assert.Equal(t, tok.Msg.GetId(), toks.Msg.GetTokens()[0].GetId())
	assert.EqualValues(t, 1, toks.Msg.GetTokens()[0].GetUses())
	assert.Equal(t, map[string]string{"env": "prod"}, toks.Msg.GetTokens()[0].GetLabels())
	assert.Equal(t, e.owner.String(), toks.Msg.GetTokens()[0].GetCreatedBy())

	for name, call := range map[string]func(werbotv1connect.HostServiceClient) error{
		"RevokeHost": func(c werbotv1connect.HostServiceClient) error {
			_, err := c.RevokeHost(ctx, connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{Id: id}))
			return err
		},
		"CreateJoinToken": func(c werbotv1connect.HostServiceClient) error {
			_, err := c.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "x"}))
			return err
		},
		"ListJoinTokens": func(c werbotv1connect.HostServiceClient) error {
			_, err := c.ListJoinTokens(ctx, connect.NewRequest(&werbotv1.HostServiceListJoinTokensRequest{}))
			return err
		},
		"RevokeJoinToken": func(c werbotv1connect.HostServiceClient) error {
			_, err := c.RevokeJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceRevokeJoinTokenRequest{Id: tok.Msg.GetId()}))
			return err
		},
	} {
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(call(pub)), name+" without principal")
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(call(member)), name+" as member")
	}

	_, err = owner.RevokeJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceRevokeJoinTokenRequest{Id: tok.Msg.GetId()}))
	require.NoError(t, err)
	_, err = pub.Enroll(ctx, connect.NewRequest(hostEnrollReq(t, raw, newSigner(t), "web-2")))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "revoked token")
	assert.Equal(t, "invalid join token: permission denied", err.(*connect.Error).Message())

	_, err = owner.RevokeHost(ctx, connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{Id: id}))
	require.NoError(t, err)
	hosts, err = owner.ListHosts(ctx, connect.NewRequest(&werbotv1.HostServiceListHostsRequest{}))
	require.NoError(t, err)
	assert.NotNil(t, hosts.Msg.GetHosts()[0].GetRevokedAt())
	_, err = pub.BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: id}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "revoked host")
	_, err = pub.BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: uuid.NewString()}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "unknown host")
}

func TestHostServiceRPCRegister(t *testing.T) {
	e, c := hostRPCSetup(t)
	ctx := context.Background()
	tok, err := c["owner"].CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "ci",
		ExpiresIn: durationpb.New(2 * time.Hour), MaxUses: 3}))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(2*time.Hour), tok.Msg.GetExpiresAt().AsTime(), time.Minute)

	req := hostEnrollReq(t, tok.Msg.GetToken(), newSigner(t), "127.0.0.1")
	req.Register = &werbotv1.HostRegister{Name: "web-1", Login: "alice", Labels: map[string]string{"env": "dev"}}
	en, err := c[""].Enroll(ctx, connect.NewRequest(req))
	require.NoError(t, err)
	require.NotEmpty(t, en.Msg.GetResourceId())
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM resource WHERE id = $1 AND name = 'web-1'", en.Msg.GetResourceId()))

	req = hostEnrollReq(t, tok.Msg.GetToken(), newSigner(t), "127.0.0.2")
	req.Register = &werbotv1.HostRegister{Name: "web-2", Login: "alice", PoolId: uuid.NewString()}
	_, err = c[""].Enroll(ctx, connect.NewRequest(req))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "unknown pool")
	assert.Contains(t, err.Error(), "gateway not found")
}

// TestHostServiceRPCValidation: the protovalidate limits of HostService (G9)
// and the handler's own parsing refuse bad input before any use case.
func TestHostServiceRPCValidation(t *testing.T) {
	_, c := hostRPCSetup(t)
	ctx := context.Background()
	s := newSigner(t)
	enroll := func(mut func(*werbotv1.HostServiceEnrollRequest)) error {
		req := hostEnrollReq(t, "wht_x", s, "web-1")
		mut(req)
		_, err := c[""].Enroll(ctx, connect.NewRequest(req))
		return err
	}
	for name, mut := range map[string]func(*werbotv1.HostServiceEnrollRequest){
		"empty token":     func(r *werbotv1.HostServiceEnrollRequest) { r.Token = "" },
		"hostname 254":    func(r *werbotv1.HostServiceEnrollRequest) { r.Hostname = strings.Repeat("a", 254) },
		"two host keys":   func(r *werbotv1.HostServiceEnrollRequest) { r.HostKeys = append(r.HostKeys, r.HostKeys[0]) },
		"no principals":   func(r *werbotv1.HostServiceEnrollRequest) { r.Principals = nil },
		"33 principals":   func(r *werbotv1.HostServiceEnrollRequest) { r.Principals = make([]string, 33) },
		"empty principal": func(r *werbotv1.HostServiceEnrollRequest) { r.Principals = []string{""} },
		"no signature":    func(r *werbotv1.HostServiceEnrollRequest) { r.Signature = nil },
		"bad host key":    func(r *werbotv1.HostServiceEnrollRequest) { r.HostKeys = []string{"ssh-ed25519 !!!"} },
		"two keys in a line": func(r *werbotv1.HostServiceEnrollRequest) {
			r.HostKeys = []string{r.HostKeys[0] + "\n" + r.HostKeys[0]}
		},
		"bad pool id": func(r *werbotv1.HostServiceEnrollRequest) {
			r.Register = &werbotv1.HostRegister{Name: "web-1", PoolId: "x"}
		},
	} {
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(enroll(mut)), name)
	}

	id := uuid.NewString()
	renew := func(req *werbotv1.HostServiceRenewRequest) connect.Code {
		_, err := c[""].Renew(ctx, connect.NewRequest(req))
		return connect.CodeOf(err)
	}
	good := func() *werbotv1.HostServiceRenewRequest {
		return &werbotv1.HostServiceRenewRequest{HostId: id, Nonce: make([]byte, 32), Signature: []byte{1}, HostKey: keyLine(s.PublicKey())}
	}
	for name, mut := range map[string]func(*werbotv1.HostServiceRenewRequest){
		"nonce 31":       func(r *werbotv1.HostServiceRenewRequest) { r.Nonce = r.Nonce[:31] },
		"no signature":   func(r *werbotv1.HostServiceRenewRequest) { r.Signature = nil },
		"signature 1025": func(r *werbotv1.HostServiceRenewRequest) { r.Signature = make([]byte, 1025) },
		"no host key":    func(r *werbotv1.HostServiceRenewRequest) { r.HostKey = "" },
		"bad host key":   func(r *werbotv1.HostServiceRenewRequest) { r.HostKey = "nope" },
		"bad host id":    func(r *werbotv1.HostServiceRenewRequest) { r.HostId = "x" },
	} {
		req := good()
		mut(req)
		assert.Equal(t, connect.CodeInvalidArgument, renew(req), name)
	}
	assert.Equal(t, connect.CodePermissionDenied, renew(good()), "a well-formed renewal without a nonce")

	_, err := c[""].BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "BeginRenew bad id")
	_, err = c["owner"].RevokeHost(ctx, connect.NewRequest(&werbotv1.HostServiceRevokeHostRequest{Id: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "RevokeHost bad id")
	_, err = c["owner"].RevokeJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceRevokeJoinTokenRequest{Id: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "RevokeJoinToken bad id")
	_, err = c["owner"].CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "x",
		ExpiresIn: durationpb.New(0)}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "explicit 0s expires_in")
	_, err = c["owner"].CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{Name: "x", MaxUses: 100001}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "max_uses 100001")
}
