package tunnel

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"reflect"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// targetCall is one SignTargetCert call of the fake.
type targetCall struct {
	org, instance, session uuid.UUID
	login                  string
	pub                    []byte
}

// targetCertsFake signs every key with its CA, or answers err; it records the calls.
type targetCertsFake struct {
	mu    sync.Mutex
	ca    gossh.Signer
	err   error
	calls []targetCall
}

func (f *targetCertsFake) SignTargetCert(_ context.Context, orgID, instanceID, sessionID uuid.UUID, login string, pub gossh.PublicKey) (*gossh.Certificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, targetCall{orgID, instanceID, sessionID, login, pub.Marshal()})
	if f.err != nil {
		return nil, f.err
	}
	c := &gossh.Certificate{Key: pub, CertType: gossh.UserCert, KeyId: "werbot:" + sessionID.String(),
		ValidPrincipals: []string{login}, ValidBefore: uint64(time.Now().Add(time.Hour).Unix())} //nolint:gosec // a time after 1970
	return c, c.SignCert(rand.Reader, f.ca)
}

func (f *targetCertsFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func edKey(t *testing.T) (gossh.PublicKey, gossh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s.PublicKey(), s
}

func signTargetCall(g *gw, session, login string, pub []byte) (*gatewayv1.SignTargetCertResponse, error) {
	res, err := g.client.SignTargetCert(ctx, connect.NewRequest(&gatewayv1.SignTargetCertRequest{SessionId: session, Login: login, PublicKey: pub}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// signBench is a tunnel whose signer is f, an instance of it and a session key.
func signBench(t *testing.T) (*targetCertsFake, *gw, gossh.PublicKey) {
	t.Helper()
	_, ca := edKey(t)
	f := &targetCertsFake{ca: ca}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { d.TargetCerts = f })
	pub, _ := edKey(t)
	return f, b.instance(t, b.org, uuid.New()), pub
}

// SignTargetCert signs for the caller's organization and instance from its
// certificate, never from the request, and answers the certificate in wire form.
func TestSignTargetCertRPC(t *testing.T) {
	f, g, pub := signBench(t)
	sid := uuid.New()
	res, err := signTargetCall(g, sid.String(), "alice", pub.Marshal())
	if err != nil {
		t.Fatal(err)
	}
	got, err := gossh.ParsePublicKey(res.GetCertificate())
	if err != nil {
		t.Fatal(err)
	}
	if cert, ok := got.(*gossh.Certificate); !ok || !bytes.Equal(cert.Key.Marshal(), pub.Marshal()) ||
		!bytes.Equal(cert.SignatureKey.Marshal(), f.ca.PublicKey().Marshal()) {
		t.Fatal("the answer is not the signed certificate of the session key")
	}
	if want := (targetCall{g.OrgID, g.InstanceID, sid, "alice", pub.Marshal()}); !reflect.DeepEqual(f.calls, []targetCall{want}) {
		t.Fatalf("calls %+v, want %+v", f.calls, want)
	}
}

// A refusal of the signer keeps its code; a malformed request is
// InvalidArgument before any call.
func TestSignTargetCertRPCRejects(t *testing.T) {
	f, g, pub := signBench(t)
	sid := uuid.NewString()
	for _, tc := range []struct {
		err  error
		code connect.Code
	}{
		{apperr.ErrNotFound, connect.CodeNotFound},
		{apperr.ErrFailedPrecondition, connect.CodeFailedPrecondition},
		{apperr.ErrPermissionDenied, connect.CodePermissionDenied},
		{apperr.ErrInvalidArgument, connect.CodeInvalidArgument},
	} {
		f.err = tc.err
		_, err := signTargetCall(g, sid, "alice", pub.Marshal())
		wantCode(t, err, tc.code, "")
	}

	f.err = nil
	n := f.count()
	for what, req := range map[string]*gatewayv1.SignTargetCertRequest{
		"session_id": {SessionId: "x", Login: "alice", PublicKey: pub.Marshal()},
		"public_key": {SessionId: sid, Login: "alice", PublicKey: []byte("not a key")},
		"login":      {SessionId: sid, PublicKey: pub.Marshal()},
	} {
		_, err := g.client.SignTargetCert(ctx, connect.NewRequest(req))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("%s: err = %v, want InvalidArgument", what, err)
		}
	}
	if f.count() != n {
		t.Fatal("a malformed request reached the signer")
	}
}

// Without a signer SignTargetCert is unimplemented.
func TestSignTargetCertUnimplemented(t *testing.T) {
	b := newBenchTLS(t, nil, nil)
	g := b.instance(t, b.org, uuid.New())
	pub, _ := edKey(t)
	_, err := signTargetCall(g, uuid.NewString(), "alice", pub.Marshal())
	wantCode(t, err, connect.CodeUnimplemented, "")
}
