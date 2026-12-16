package tunnel

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/apperr"
)

// credBench is a bench whose credentials are a credFake.
func credBench(t *testing.T) (*bench, *credFake, *gw) {
	t.Helper()
	c := &credFake{secret: Secret{Kind: "password", Value: []byte("pw-marker")}, version: 42}
	b := newBenchTLS(t, nil, nil, func(d *Deps) { c.fake = d.Credentials.(*fake); d.Credentials = c })
	return b, c, b.instance(t, b.org, uuid.New())
}

// sameCaller reports whether a is the instance b: pool, instance and organization.
func sameCaller(a, b Gateway) bool {
	return a.ID == b.ID && a.InstanceID == b.InstanceID && a.OrgID == b.OrgID
}

// sameWrite reports whether a and b check the same write of the same caller.
func sameWrite(a, b credCall) bool {
	return sameCaller(a.g, b.g) && a.id == b.id && a.approval == b.approval && bytes.Equal(a.sha, b.sha)
}

// writeCall asks g for the write credential.
func writeCall(g *gw, session, approval string, sum []byte) (*gatewayv1.GetWriteCredentialResponse, error) {
	res, err := g.client.GetWriteCredential(ctx, connect.NewRequest(&gatewayv1.GetWriteCredentialRequest{SessionId: session, ApprovalId: approval, OpSha256: sum}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// GetWriteCredential asks the server's binding check with the caller from
// the certificate and answers its secret; a refusal keeps its code; invalid
// ids and a hash of another length are InvalidArgument before any check.
func TestGetWriteCredential(t *testing.T) {
	_, c, g := credBench(t)
	session, approval, sha := uuid.New(), uuid.New(), sha256.Sum256([]byte("UPDATE t SET a = 1"))
	res, err := writeCall(g, session.String(), approval.String(), sha[:])
	if err != nil {
		t.Fatal(err)
	}
	if res.GetCredential().GetKind() != "password" || !bytes.Equal(res.GetCredential().GetValue(), []byte("pw-marker")) {
		t.Fatal("credential not returned")
	}
	if len(c.writes) != 1 || !sameWrite(c.writes[0], credCall{g: g.Gateway, id: session, approval: approval, sha: sha[:]}) {
		t.Fatalf("binding check called with %+v", c.writes)
	}

	for _, bad := range [][3]any{{"x", approval.String(), sha[:]}, {session.String(), "x", sha[:]}, {session.String(), approval.String(), sha[:31]}} {
		_, err := writeCall(g, bad[0].(string), bad[1].(string), bad[2].([]byte))
		wantCode(t, err, connect.CodeInvalidArgument, "")
	}
	c.err = connect.NewError(connect.CodePermissionDenied, fmt.Errorf("write not approved"))
	_, err = writeCall(g, session.String(), approval.String(), sha[:])
	wantCode(t, err, connect.CodePermissionDenied, "write not approved")
	if len(c.writes) != 2 {
		t.Fatalf("%d binding checks, want 2", len(c.writes))
	}
}

// sameProbe reports whether c is the probe lookup of caller g for resource at
// configuration version 9 and slot.
func sameProbe(c credCall, g Gateway, resource uuid.UUID, slot string) bool {
	return sameCaller(c.g, g) && c.id == resource && c.config == 9 && c.slot == slot
}

// probeCall calls GetProbeCredential for resource, slot and configuration
// version 9.
func probeCall(g *gw, resource uuid.UUID, slot string) (*gatewayv1.GetProbeCredentialResponse, error) {
	res, err := g.client.GetProbeCredential(ctx, connect.NewRequest(&gatewayv1.GetProbeCredentialRequest{ResourceId: resource.String(), Slot: slot, ConfigVersion: 9}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// GetProbeCredential serves the agent_readonly slot: an unknown slot is
// InvalidArgument (request validation) without a lookup; the lookup gets the
// slot and the snapshot's configuration version (Ruling C16); the answer
// carries the check version.
func TestGetProbeCredentialSlot(t *testing.T) {
	_, c, g := credBench(t)
	resource := uuid.New()
	for _, slot := range []string{"Primary", "x", ""} {
		_, err := probeCall(g, resource, slot)
		wantCode(t, err, connect.CodeInvalidArgument, "")
	}
	if len(c.probes) != 0 {
		t.Fatal("an unknown slot was looked up")
	}
	res, err := probeCall(g, resource, "agent_readonly")
	if err != nil {
		t.Fatal(err)
	}
	if res.GetVersion() != 42 || !bytes.Equal(res.GetCredential().GetValue(), []byte("pw-marker")) {
		t.Fatal("credential or version not returned")
	}
	if len(c.probes) != 1 || !sameProbe(c.probes[0], g.Gateway, resource, "agent_readonly") {
		t.Fatalf("probe lookup called with %+v", c.probes)
	}
}

// GetProbeCredential serves the primary slot too (Ruling G1; Credentials
// refuses it for types without ReadonlyPrimary); lookup errors map to their
// Connect codes.
func TestGetProbeCredentialPrimaryAndErrors(t *testing.T) {
	_, c, g := credBench(t)
	resource := uuid.New()
	if _, err := probeCall(g, resource, "primary"); err != nil || len(c.probes) != 1 || c.probes[0].slot != "primary" {
		t.Fatalf("the primary slot was not looked up: %v", err)
	}
	c.err = fmt.Errorf("slot: %w", apperr.ErrInvalidArgument)
	_, err := probeCall(g, resource, "primary")
	wantCode(t, err, connect.CodeInvalidArgument, "")
	c.err = fmt.Errorf("resource not found: %w", apperr.ErrNotFound)
	_, err = probeCall(g, resource, "agent_readonly")
	wantCode(t, err, connect.CodeNotFound, "")
}

// StartSession asks for the agent slot only for an agent's session.
func TestStartSessionRevealsAgentSlot(t *testing.T) {
	b, c, g := credBench(t)
	b.f.with(func(f *fake) { f.owned, f.ownedType = true, "postgres" })
	for _, run := range []string{uuid.NewString(), ""} {
		_, err := g.client.StartSession(ctx, connect.NewRequest(&gatewayv1.StartSessionRequest{UserId: uuid.NewString(),
			ResourceId: uuid.NewString(), ClientIp: "10.1.2.3", Kind: "stream", Target: "db:5432", AgentRunId: run}))
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(c.reveals) != 2 || c.reveals[0].start.AgentRunID == nil || c.reveals[1].start.AgentRunID != nil || c.reveals[0].typ != "postgres" {
		t.Fatalf("reveals %+v, want agent then person", c.reveals)
	}
}

// AuthenticateUser sends an agent run's database limits; statement_timeout_ms is milliseconds.
func TestAuthenticateUserAgentLimits(t *testing.T) {
	u := User{ID: uuid.New(), Agent: &AgentRef{AgentID: uuid.New(), RunID: uuid.New(),
		Limits: AgentLimits{MaxRows: 50, MaxResultBytes: 1 << 20, StatementTimeout: 30 * time.Second, MaxQueries: 1000}}}
	l := agentInfo(u).GetLimits()
	if l.GetMaxRows() != 50 || l.GetMaxResultBytes() != 1048576 || l.GetStatementTimeoutMs() != 30000 || l.GetMaxQueries() != 1000 {
		t.Fatalf("limits %v", l)
	}
	if agentInfo(User{ID: uuid.New()}) != nil {
		t.Fatal("a person has no agent info")
	}
}

// A heartbeat's probe result carries the agent_readonly check unchanged with
// the time the check ended; a check without that time is dropped, the probe
// result stays.
func TestHeartbeatHealthAgentReadonly(t *testing.T) {
	id := uuid.New()
	at := time.Now().Add(-time.Second)
	got, dropped := heartbeatHealth([]*gatewayv1.ResourceHealth{{ResourceId: id.String(), Ok: true, CheckedAt: timestamppb.Now(),
		AgentReadonlyStatus: "has_write", AgentReadonlyDetail: "INSERT on db.public.t", AgentReadonlyVersion: 7,
		AgentReadonlyCheckedAt: timestamppb.New(at)}})
	if dropped != 0 || len(got) != 1 {
		t.Fatalf("got %v dropped %d", got, dropped)
	}
	if h := got[0]; h.AgentReadonlyStatus != "has_write" || h.AgentReadonlyDetail != "INSERT on db.public.t" || h.AgentReadonlyVersion != 7 ||
		!h.AgentReadonlyCheckedAt.Equal(at) {
		t.Fatalf("health %+v", h)
	}

	got, dropped = heartbeatHealth([]*gatewayv1.ResourceHealth{{ResourceId: id.String(), Ok: true, CheckedAt: timestamppb.Now(),
		AgentReadonlyStatus: "ok", AgentReadonlyVersion: 7}})
	if dropped != 0 || len(got) != 1 || !got[0].OK {
		t.Fatalf("got %v dropped %d", got, dropped)
	}
	if h := got[0]; h.AgentReadonlyStatus != "" || h.AgentReadonlyVersion != 0 {
		t.Fatalf("a check without its time must be dropped: %+v", h)
	}
}

// credentialOf passes the login name of the admin slot to the gateway.
func TestCredentialOfUsername(t *testing.T) {
	got := credentialOf(Secret{Kind: "password", Value: []byte("pw-marker"), Ref: "vault://main/kv/db#pw", Username: "wb_admin"})
	want := &gatewayv1.Credential{Kind: "password", Value: []byte("pw-marker"), Ref: "vault://main/kv/db#pw", Username: "wb_admin"}
	if !proto.Equal(want, got) {
		t.Fatalf("credential %v", got.GetUsername())
	}
}
