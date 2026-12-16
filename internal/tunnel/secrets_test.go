package tunnel

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// storesBench is a bench whose secret stores are a storesFake.
func storesBench(t *testing.T) (*storesFake, *gw) {
	t.Helper()
	s := &storesFake{secret: "sid-marker", jwt: "jwt-marker", cert: []byte("cert-marker"), exp: time.Unix(1_900_000_000, 0)}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.SecretStores = s })
	return s, b.instance(t, b.org, uuid.New())
}

func storeAuthCall(g *gw, store string) (*gatewayv1.GetSecretStoreAuthResponse, error) {
	res, err := g.client.GetSecretStoreAuth(ctx, connect.NewRequest(&gatewayv1.GetSecretStoreAuthRequest{StoreId: store}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func jwtCall(g *gw, store string) (*gatewayv1.IssueWorkloadJWTResponse, error) {
	res, err := g.client.IssueWorkloadJWT(ctx, connect.NewRequest(&gatewayv1.IssueWorkloadJWTRequest{StoreId: store}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// GetSecretStoreAuth asks for the store of the caller from the certificate
// and answers its secret; a refusal keeps its code; an invalid id is
// InvalidArgument before any lookup.
func TestGetSecretStoreAuthRPC(t *testing.T) {
	s, g := storesBench(t)
	store := uuid.New()
	res, err := storeAuthCall(g, store.String())
	if err != nil {
		t.Fatal(err)
	}
	if res.GetSecret() != "sid-marker" {
		t.Fatal("secret not returned")
	}
	if len(s.auths) != 1 || !sameCaller(s.auths[0].g, g.Gateway) || s.auths[0].store != store {
		t.Fatalf("lookup called with %+v", s.auths)
	}
	_, err = storeAuthCall(g, "x")
	wantCode(t, err, connect.CodeInvalidArgument, "")
	for code, err := range map[connect.Code]error{
		connect.CodeNotFound:           fmt.Errorf("secret store not found: %w", apperr.ErrNotFound),
		connect.CodeFailedPrecondition: fmt.Errorf("secret store has no auth secret: %w", apperr.ErrFailedPrecondition),
	} {
		s.err = err
		_, got := storeAuthCall(g, store.String())
		wantCode(t, got, code, "")
	}
	if len(s.auths) != 3 || len(s.jwts) != 0 {
		t.Fatalf("%d lookups, %d jwts; want 3, 0", len(s.auths), len(s.jwts))
	}
}

// IssueWorkloadJWT asks for the caller's JWT of the store and answers it with
// its expiry; a refusal keeps its code; an invalid id is InvalidArgument.
func TestIssueWorkloadJWTRPC(t *testing.T) {
	s, g := storesBench(t)
	store := uuid.New()
	res, err := jwtCall(g, store.String())
	if err != nil {
		t.Fatal(err)
	}
	if res.GetJwt() != "jwt-marker" || !res.GetExpiresAt().AsTime().Equal(s.exp) {
		t.Fatalf("jwt not returned, expires_at %v", res.GetExpiresAt().AsTime())
	}
	if len(s.jwts) != 1 || !sameCaller(s.jwts[0].g, g.Gateway) || s.jwts[0].store != store {
		t.Fatalf("issue called with %+v", s.jwts)
	}
	_, err = jwtCall(g, "x")
	wantCode(t, err, connect.CodeInvalidArgument, "")
	s.err = fmt.Errorf("secret store not found: %w", apperr.ErrNotFound)
	_, err = jwtCall(g, store.String())
	wantCode(t, err, connect.CodeNotFound, "")
}

// Without SecretStores both RPCs are unimplemented.
func TestSecretStoreRPCsUnimplemented(t *testing.T) {
	b := newBench(t, nil)
	g := b.instance(t, b.org, uuid.New())
	_, err := storeAuthCall(g, uuid.NewString())
	wantCode(t, err, connect.CodeUnimplemented, "")
	_, err = jwtCall(g, uuid.NewString())
	wantCode(t, err, connect.CodeUnimplemented, "")
}

// A credential reference reaches the gateway as kind and ref without a value,
// on StartSession and on the write and probe credentials.
func TestStartSessionCredentialRef(t *testing.T) {
	b, c, g := credBench(t)
	b.f.with(func(f *fake) { f.owned = true })
	ref := Secret{Kind: "password", Ref: "vault://main/secret/app/db#password"}
	c.secret = ref
	start, err := g.client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: uuid.NewString(),
		ResourceId: uuid.NewString(), ClientIp: "10.1.2.3", Kind: "stream", Target: "db:5432"}))
	if err != nil {
		t.Fatal(err)
	}
	write, err := writeCall(g, uuid.NewString(), uuid.NewString(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	probe, err := g.client.GetProbeCredential(ctx, connect.NewRequest(&gatewayv1.GetProbeCredentialRequest{
		ResourceId: uuid.NewString(), Slot: "agent_readonly", ConfigVersion: 9}))
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []*gatewayv1.Credential{start.Msg.GetCredential(), write.GetCredential(), probe.Msg.GetCredential()} {
		if got.GetKind() != ref.Kind || got.GetRef() != ref.Ref || len(got.GetValue()) != 0 {
			t.Fatalf("credential %v, want kind and ref only", got)
		}
	}
}

// fetch is a valid secret fetch of path.
func fetch(path string) *gatewayv1.SecretFetch {
	return &gatewayv1.SecretFetch{Store: "main", Mount: "secret", Path: path, Version: 3}
}

// EndSession passes the secret fetches, alone or with a result, to
// Sessions.End; more than 64 fetches, a store outside the name pattern, a
// mount or path over its bound, a negative version and an error other than
// the two refusals are InvalidArgument and end nothing.
func TestEndSessionSecretFetchBounds(t *testing.T) {
	rs := &resultSessions{}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { rs.fake = d.Sessions.(*fake); d.Sessions = rs })
	g := b.instance(t, b.org, uuid.New())
	end := func(fs ...*gatewayv1.SecretFetch) error {
		_, err := g.client.EndSession(ctx, connect.NewRequest(&gatewayv1.EndSessionRequest{SessionId: uuid.NewString(),
			Reason: "closed", SecretFetches: fs}))
		return err
	}
	ok := make([]*gatewayv1.SecretFetch, 64)
	for i := range ok {
		ok[i] = fetch(fmt.Sprint("app/", i))
	}
	ok[1].Version, ok[1].Error = 0, "credential reference not found"
	ok[2].Error = "credential store unavailable"
	if err := end(ok...); err != nil {
		t.Fatal(err)
	}
	if len(rs.results) != 1 || rs.results[0] == nil || len(rs.results[0].SecretFetches) != 64 {
		t.Fatalf("End results %+v, want one with 64 fetches", rs.results)
	}
	want := []SecretFetch{{Store: "main", Mount: "secret", Path: "app/0", Version: 3},
		{Store: "main", Mount: "secret", Path: "app/1", Error: "credential reference not found"},
		{Store: "main", Mount: "secret", Path: "app/2", Version: 3, Error: "credential store unavailable"}}
	if got := rs.results[0].SecretFetches[:3]; !reflect.DeepEqual(got, want) {
		t.Fatalf("fetches %+v, want %+v", got, want)
	}

	bad := []*gatewayv1.SecretFetch{
		{Store: "Main", Mount: "secret", Path: "a"},
		{Store: "", Mount: "secret", Path: "a"},
		{Store: strings.Repeat("a", 64), Mount: "secret", Path: "a"},
		{Store: "main", Mount: strings.Repeat("m", 129), Path: "a"},
		{Store: "main", Mount: "secret", Path: strings.Repeat("p", 513)},
		{Store: "main", Mount: "secret", Path: "a", Version: -1},
		{Store: "main", Mount: "secret", Path: "a", Error: "boom"},
	}
	for _, f := range bad {
		wantCode(t, end(f), connect.CodeInvalidArgument, "")
	}
	wantCode(t, end(append(ok, fetch("app/64"))...), connect.CodeInvalidArgument, "")
	if len(rs.results) != 1 {
		t.Fatalf("%d ends, want 1", len(rs.results))
	}
}

func certCall(g *gw, store string, csr []byte) (*gatewayv1.IssueWorkloadCertResponse, error) {
	res, err := g.client.IssueWorkloadCert(ctx, connect.NewRequest(&gatewayv1.IssueWorkloadCertRequest{StoreId: store, CsrDer: csr}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// IssueWorkloadCert passes the caller, the store and the CSR on and answers
// the certificate with its expiry; a refusal keeps its code; an invalid id,
// an empty CSR and one over 4096 bytes are InvalidArgument before any call.
func TestIssueWorkloadCertTunnelRPC(t *testing.T) {
	s, g := storesBench(t)
	store := uuid.New()
	csr := []byte("csr")
	res, err := certCall(g, store.String(), csr)
	if err != nil {
		t.Fatal(err)
	}
	if string(res.GetCertPem()) != "cert-marker" || !res.GetExpiresAt().AsTime().Equal(s.exp) {
		t.Fatalf("certificate not returned, expires_at %v", res.GetExpiresAt().AsTime())
	}
	if len(s.certs) != 1 || !sameCaller(s.certs[0].g, g.Gateway) || s.certs[0].store != store || string(s.csrs[0]) != "csr" {
		t.Fatalf("issue called with %+v", s.certs)
	}
	for _, c := range []struct {
		store string
		csr   []byte
	}{{"x", csr}, {store.String(), nil}, {store.String(), make([]byte, 4097)}} {
		_, err = certCall(g, c.store, c.csr)
		wantCode(t, err, connect.CodeInvalidArgument, "")
	}
	_, err = certCall(g, store.String(), make([]byte, 4096))
	if err != nil {
		t.Fatal("a 4096-byte CSR is accepted:", err)
	}
	s.err = fmt.Errorf("workload key must be ECDSA P-256: %w", apperr.ErrInvalidArgument)
	_, err = certCall(g, store.String(), csr)
	wantCode(t, err, connect.CodeInvalidArgument, "")
	if len(s.certs) != 3 {
		t.Fatalf("%d issues, want 3", len(s.certs))
	}
	b := newBench(t, nil)
	_, err = certCall(b.instance(t, b.org, uuid.New()), store.String(), csr)
	wantCode(t, err, connect.CodeUnimplemented, "")
}

// EndSession passes version_id and refetch of a fetch on; a version_id
// outside its pattern is InvalidArgument and ends nothing.
func TestEndSessionSecretFetchVersion(t *testing.T) {
	rs := &resultSessions{}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { rs.fake = d.Sessions.(*fake); d.Sessions = rs })
	g := b.instance(t, b.org, uuid.New())
	end := func(fs ...*gatewayv1.SecretFetch) error {
		_, err := g.client.EndSession(ctx, connect.NewRequest(&gatewayv1.EndSessionRequest{SessionId: uuid.NewString(),
			Reason: "closed", SecretFetches: fs}))
		return err
	}
	if err := end(&gatewayv1.SecretFetch{Store: "main", Path: "db", VersionId: "AWSPENDING", Refetch: true}); err != nil {
		t.Fatal(err)
	}
	want := []SecretFetch{{Store: "main", Path: "db", VersionID: "AWSPENDING", Refetch: true}}
	if len(rs.results) != 1 || !reflect.DeepEqual(rs.results[0].SecretFetches, want) {
		t.Fatalf("End results %+v, want %+v", rs.results, want)
	}
	for _, v := range []string{"a/b", strings.Repeat("v", 129)} {
		wantCode(t, end(&gatewayv1.SecretFetch{Store: "main", Path: "db", VersionId: v}), connect.CodeInvalidArgument, "")
	}
	if len(rs.results) != 1 {
		t.Fatalf("%d ends, want 1", len(rs.results))
	}
}
