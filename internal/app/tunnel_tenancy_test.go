package app

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/principal"
)

// planeDecision says how the ids in the requests of a gateway method stay inside the
// organization of the gateway's certificate: cases of TestTunnelTenancy by field, the tests
// ("<directory>.<name>") that prove it, or noID, which TestTunnelTenancyDecisions checks.
type planeDecision struct {
	foreign map[string]foreignCase
	proved  []string
	noID    bool
}

// planeDecisions has every method of gateway.v1, by "<service>/<method>". A new method
// needs a line here.
var planeDecisions = map[string]planeDecision{
	"TunnelService/Connect": {proved: []string{"internal/app.TestE2ECredentialIsolation", "internal/inventory.TestReportHealthSkipsForeign",
		"internal/session.TestUpdateCountersBatch", "internal/app.TestTunnelTenancyHeartbeat"}},
	"TunnelService/AuthenticateUser": {foreign: map[string]foreignCase{"cert": loginByCert}, proved: []string{"internal/identity.TestLookupSSHKeyAndLogin",
		"internal/agentic.TestCheckRun", "internal/app.TestTunnelUsersByWebTicket"}}, // the run of the certificate, and the ticket
	"TunnelService/StartSession": {foreign: map[string]foreignCase{"agent_run_id": sessionOfRun, "parent_session_id": sessionOfParent,
		"app_session_id": sessionOfApp}, proved: []string{"internal/app.TestE2ECredentialIsolation", "internal/app.TestStartsOfForeignGateway",
		"internal/app.TestSessionStartRequiresMember", "internal/app.TestTunnelTenancyToolCall"}},
	"TunnelService/EndSession":           {proved: []string{"internal/session.TestEndForeign"}},
	"TunnelService/PinHostKey":           {proved: []string{"internal/inventory.TestOwnedBy", "internal/inventory.TestCrossOrgInvisible", "internal/session.TestSessionSupport"}},
	"TunnelService/RenewCertificate":     {noID: true},
	"TunnelService/UploadRecordingChunk": {proved: []string{"internal/session.TestIngestOtherOrg"}},
	"TunnelService/FinishRecording":      {foreign: map[string]foreignCase{"session_id": finishRecording}},
	"TunnelService/RequestApproval": {foreign: map[string]foreignCase{"agent_run_id": approvalOfRun},
		proved: []string{"internal/inventory.TestOwnedBy", "internal/access.TestCommandApprovalInput"}}, // the resource and the user
	"TunnelService/GetApproval":        {foreign: map[string]foreignCase{"approval_id": getApproval}},
	"TunnelService/RecordDenial":       {proved: []string{"internal/app.TestRecordDenialRPC"}},
	"TunnelService/Stream":             {proved: []string{"internal/relay.TestBridgeRejectsForeignCaller"}},
	"TunnelService/CreateMFAChallenge": {proved: []string{"internal/inventory.TestOwnedBy", "internal/identity.TestCreateMFAChallenge"}},
	"TunnelService/VerifyMFATOTP":      {foreign: map[string]foreignCase{"challenge_id": verifyTOTP}},
	"TunnelService/GetMFAChallenge":    {foreign: map[string]foreignCase{"challenge_id": getChallenge}},
	"TunnelService/GetWriteCredential": {proved: []string{"internal/app.TestGetWriteCredentialBindings"}},
	"TunnelService/GetProbeCredential": {proved: []string{"internal/app.TestGetProbeCredential"}},
	"TunnelService/ReportMCPTools":     {proved: []string{"internal/inventory.TestReportMCPToolsForeignPool", "internal/session.TestSessionSupport"}},
	"TunnelService/RefreshCredential":  {foreign: map[string]foreignCase{"session_id": refreshCredential}},
	"TunnelService/SignTargetCert":     {proved: []string{"internal/identity.TestSignTargetCertRejects"}},
	"TunnelService/GetSecretStoreAuth": {proved: []string{"internal/app.TestGetSecretStoreAuthForeignPoolDenied"}},
	"TunnelService/IssueWorkloadJWT":   {proved: []string{"internal/app.TestIssueWorkloadJWTForeignOrgDenied"}},
	"TunnelService/IssueWorkloadCert":  {proved: []string{"internal/app.TestIssueWorkloadCertForeignPoolDenied"}},
	// the ids are in the payload of the module, which gets the organization of the certificate
	"TunnelService/ModuleCall":        {proved: []string{"internal/app.TestModuleCallEmbedded"}},
	"TunnelService/RedeemAppCode":     {proved: []string{"internal/app.TestTunnelRedeemAppCode", "internal/app.TestTunnelAppsOtherOrg"}},
	"TunnelService/CheckAppSession":   {proved: []string{"internal/session.TestCheckAppSession"}},
	"TunnelService/GetGatewayTLSCert": {noID: true},
	"TunnelService/RevokeAppSession":  {proved: []string{"internal/session.TestRevokeAppSession"}},
}

// gatewayMethods are the methods of the services of gateway.v1, by "<service>/<method>".
func gatewayMethods() map[string]protoreflect.MethodDescriptor {
	out := map[string]protoreflect.MethodDescriptor{}
	protoregistry.GlobalFiles.RangeFilesByPackage("gateway.v1", func(f protoreflect.FileDescriptor) bool {
		for i := range f.Services().Len() {
			ms := f.Services().Get(i).Methods()
			for j := range ms.Len() {
				out[string(ms.Get(j).Parent().Name()+"/"+ms.Get(j).Name())] = ms.Get(j)
			}
		}
		return true
	})
	return out
}

// TestTunnelTenancyDecisions: every method that a gateway can call has a decision about
// the ids of another organization, no decision is left of a method that is gone, a named
// test exists, and a method without an id has none in its request.
func TestTunnelTenancyDecisions(t *testing.T) {
	methods := gatewayMethods()
	for name := range planeDecisions {
		assert.Contains(t, methods, name, "a decision without a method")
	}
	for name, m := range methods {
		d := planeDecisions[name]
		assert.True(t, len(d.foreign) > 0 || len(d.proved) > 0 || d.noID, "%s has no decision about the ids of another organization", name)
		for field := range d.foreign {
			assert.NotNil(t, m.Input().Fields().ByName(protoreflect.Name(field)), "%s: the request has no %s", name, field)
		}
		for _, test := range d.proved {
			assert.True(t, testExists(t, test), "%s: no test %s", name, test)
		}
		for i := range m.Input().Fields().Len() {
			f := m.Input().Fields().Get(i)
			id := f.Message() != nil || strings.HasSuffix(string(f.Name()), "id") || strings.HasSuffix(string(f.Name()), "ids")
			assert.False(t, d.noID && id, "%s: the request has %s", name, f.Name())
		}
	}
}

// testExists reports whether test ("<directory>.<name>") is in the source.
func testExists(t *testing.T, test string) bool {
	t.Helper()
	dir, name, _ := strings.Cut(test, ".")
	files, err := filepath.Glob(filepath.Join("../..", dir, "*_test.go"))
	require.NoError(t, err)
	for _, file := range files {
		src, err := os.ReadFile(file) //nolint:gosec // a source file of this repository
		require.NoError(t, err)
		if strings.Contains(string(src), "\nfunc "+name+"(t *testing.T) {") {
			return true
		}
	}
	return false
}

// foreignCase is a method with the id of one object.
type foreignCase struct {
	object func(t *testing.T, owner *planeOrg) (id string, call planeCall) // makes the object and the call that names it
	answer string                                                          // what the owner's gateway gets
	code   connect.Code                                                    // what every other gateway gets
}

// planeCall is a call of the gateway of o that names id.
type planeCall func(o *planeOrg, id string) (answer string, err error)

// planeOrg is an organization with a gateway instance, whose tunnel client has its
// certificate, a resource of the types ssh and mcp, and an agent run; alice is its owner.
type planeOrg struct {
	*stack
	gw            enrolled
	org           uuid.UUID
	ssh, mcp, run string
	totp          string // the secret of the owner's factor
}

func newPlaneOrg(t *testing.T, s *supportServer) *planeOrg {
	t.Helper()
	org := dbtest.Org(t, s.pool)
	owner := dbtest.User(t, s.pool, org, principal.RoleOwner)
	hc := clientIn(t, s.sys, org, owner)
	o := &planeOrg{org: org, stack: &stack{pool: s.pool, sys: s.sys, url: s.base, alice: owner.String(), api: apiClients{
		res: werbotv1connect.NewResourceServiceClient(hc, s.base), acc: werbotv1connect.NewAccessServiceClient(hc, s.base),
		gws: werbotv1connect.NewGatewayServiceClient(hc, s.base)}}}
	pool, err := o.api.gws.CreateGateway(t.Context(), connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "edge"}))
	require.NoError(t, err)
	o.gatewayID = uuid.MustParse(pool.Msg.GetGateway().GetId())
	tok, err := o.api.gws.CreateJoinToken(t.Context(), connect.NewRequest(&werbotv1.CreateJoinTokenRequest{GatewayId: o.gatewayID.String()}))
	require.NoError(t, err)
	o.gw = enroll(t, werbotv1connect.NewGatewayEnrollServiceClient(hc, s.base), tok.Msg.GetToken())
	o.ssh = o.createResource(t, o.gatewayID, "srv", "ssh", &sshv1.Config{Host: "srv.example.test", Port: 22, Login: "root"}, "", true).String()
	o.mcp = o.createResource(t, o.gatewayID, "tools", "mcp", &mcpv1.Config{Url: "https://mcp.example.test/mcp", AuthMode: "assertion"}, "", true).String()
	o.run = dbtest.AgentRun(t, s.pool, org, dbtest.Agent(t, s.pool, org, owner, "a1"), 10, 4).String()
	o.totp = enrollTOTP(t, newMFAClients(hc, s.base))
	return o
}

// TestTunnelTenancy: on a built server the gateway of A names an object of B and gets the
// answer of an id that does not exist, and nothing of either organization changes. The
// gateway of B gets through with the same id, and that of A with an object of its own.
func TestTunnelTenancy(t *testing.T) {
	s := startPlane(t)
	for name, d := range planeDecisions {
		for field, c := range d.foreign {
			t.Run(name+"."+field, func(t *testing.T) { c.check(t, s) })
		}
	}
}

func (c foreignCase) check(t *testing.T, s *supportServer) {
	t.Helper()
	a, b := newPlaneOrg(t, s), newPlaneOrg(t, s)
	own, callOwn := c.object(t, a)
	foreign, call := c.object(t, b)
	state := func() []any {
		var counted int // attempts that count for the owner of B; the job of the mails counts later
		require.NoError(t, s.sys.QueryRow(t.Context(), "SELECT coalesce(sum(count), 0) FROM rate_limit WHERE key LIKE '%' || $1 || '%' AND key NOT LIKE 'approval_mail:%'", b.alice).Scan(&counted))
		return []any{s.digest(t, a.org), s.digest(t, b.org), counted}
	}
	before := state()
	got, err := call(a, foreign)
	require.Error(t, err, "the gateway of A got %q", got)
	assert.Equal(t, c.code, connect.CodeOf(err), err)
	assert.Equal(t, before, state(), "nothing changed")
	_, unknown := call(a, uuid.NewString())
	require.Error(t, unknown)
	assert.Equal(t, unknown.Error(), err.Error(), "the answer of an id that does not exist")

	got, err = call(b, foreign)
	require.NoError(t, err, "the gateway of B")
	assert.Equal(t, c.answer, got)
	got, err = callOwn(a, own)
	require.NoError(t, err, "the gateway of A with its own object")
	assert.Equal(t, c.answer, got)
}

// answerOf is the field that get reads of an answer.
func answerOf[T any](res *connect.Response[T], err error, get func(*T) string) (string, error) {
	if err != nil {
		return "", err
	}
	return get(res.Msg), nil
}

// refreshCredential names an open session of a resource whose credential can be renewed.
var refreshCredential = foreignCase{answer: "assertion", code: connect.CodeNotFound, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	return owner.startSession(t, owner.mcp, "stream"), func(o *planeOrg, id string) (string, error) {
		res, err := o.gw.client.RefreshCredential(t.Context(), connect.NewRequest(&gatewayv1.RefreshCredentialRequest{SessionId: id}))
		return answerOf(res, err, func(m *gatewayv1.RefreshCredentialResponse) string { return m.GetCredential().GetKind() })
	}
}}

// finishRecording names a session whose recording has one chunk, with the right totals.
var finishRecording = foreignCase{code: connect.CodePermissionDenied, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, err := zw.Write([]byte(recordedLine))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	hash := hashchain.Next(hashchain.Genesis(), gz.Bytes())
	id := owner.startSession(t, owner.ssh, "terminal")
	_, err = owner.gw.client.UploadRecordingChunk(t.Context(), connect.NewRequest(&gatewayv1.UploadRecordingChunkRequest{SessionId: id, Hash: hash, Gz: gz.Bytes()}))
	require.NoError(t, err)
	return id, func(o *planeOrg, id string) (string, error) {
		_, err := o.gw.client.FinishRecording(t.Context(), connect.NewRequest(&gatewayv1.FinishRecordingRequest{
			SessionId: id, Chunks: 1, Bytes: int64(gz.Len()), FinalHash: hash}))
		return "", err
	}
}}

// requestApproval asks for a command of the owner of o in the agent run run.
func (o *planeOrg) requestApproval(t *testing.T, run string) (*connect.Response[gatewayv1.RequestApprovalResponse], error) {
	t.Helper()
	return o.gw.client.RequestApproval(t.Context(), connect.NewRequest(&gatewayv1.RequestApprovalRequest{
		UserId: o.alice, ResourceId: o.ssh, AgentRunId: run, Command: "ls"}))
}

// approvalOfRun names an agent run; the user and the resource are those of the caller.
var approvalOfRun = foreignCase{answer: "pending", code: connect.CodeInternal, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	return owner.run, func(o *planeOrg, id string) (string, error) {
		res, err := o.requestApproval(t, id)
		return answerOf(res, err, (*gatewayv1.RequestApprovalResponse).GetStatus)
	}
}}

var getApproval = foreignCase{answer: "pending", code: connect.CodeNotFound, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	asked, err := owner.requestApproval(t, owner.run)
	require.NoError(t, err)
	return asked.Msg.GetApprovalId(), func(o *planeOrg, id string) (string, error) {
		res, err := o.gw.client.GetApproval(t.Context(), connect.NewRequest(&gatewayv1.GetApprovalRequest{ApprovalId: id}))
		return answerOf(res, err, (*gatewayv1.GetApprovalResponse).GetStatus)
	}
}}

// newChallenge asks the owner of o to confirm a login.
func (o *planeOrg) newChallenge(t *testing.T) string {
	t.Helper()
	res, err := o.gw.client.CreateMFAChallenge(t.Context(), connect.NewRequest(&gatewayv1.CreateMFAChallengeRequest{
		UserId: o.alice, ResourceId: o.ssh, SshSessionId: []byte("s"), ClientIp: "127.0.0.1", Binding: mfaKeyBinding, Strength: "any"}))
	require.NoError(t, err)
	return res.Msg.GetChallengeId()
}

var getChallenge = foreignCase{answer: "pending", code: connect.CodeNotFound, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	return owner.newChallenge(t), func(o *planeOrg, id string) (string, error) {
		res, err := o.gw.client.GetMFAChallenge(t.Context(), connect.NewRequest(&gatewayv1.GetMFAChallengeRequest{ChallengeId: id}))
		return answerOf(res, err, (*gatewayv1.GetMFAChallengeResponse).GetStatus)
	}
}}

// verifyTOTP names a challenge with the right code of its user.
var verifyTOTP = foreignCase{answer: "true", code: connect.CodeNotFound, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	code := totpAt(t, owner.totp, 0)
	return owner.newChallenge(t), func(o *planeOrg, id string) (string, error) {
		res, err := o.gw.client.VerifyMFATOTP(t.Context(), connect.NewRequest(&gatewayv1.VerifyMFATOTPRequest{ChallengeId: id, Code: code}))
		return answerOf(res, err, func(m *gatewayv1.VerifyMFATOTPResponse) string { return strconv.FormatBool(m.GetOk()) })
	}
}}
