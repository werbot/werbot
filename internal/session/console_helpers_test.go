package session

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	azureportal "github.com/werbot/werbot/internal/connector/azure_portal"
	gcpconsole "github.com/werbot/werbot/internal/connector/gcp_console"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/samlidp/samltest"
)

const (
	testSP      = "https://sp.example.test/metadata"
	testACS     = "https://sp.example.test/acs"
	testTenant  = "0a1b2c3d-0000-4000-8000-000000000001"
	testClient  = "192.0.2.1" // httptest.NewRequest
	azureSP     = "https://login.microsoftonline.com/" + testTenant + "/"
	azureACS    = "https://login.microsoftonline.com/login.srf"
	azureEmail  = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"
	memberEmail = "alice@example.test"
)

// consoleAsk is one question to the access rule.
type consoleAsk struct {
	p        principal.Principal
	resource uuid.UUID
	ip       netip.Addr
}

// fakeConsoles is ConsoleAccess and ConsoleUsers: refusal answers every
// check, user and readErr every read.
type fakeConsoles struct {
	refusal error
	user    ConsoleUser
	readErr error
	asked   []consoleAsk
}

func (f *fakeConsoles) CheckConsole(_ context.Context, p principal.Principal, resourceID uuid.UUID, ip netip.Addr) error {
	f.asked = append(f.asked, consoleAsk{p, resourceID, ip})
	return f.refusal
}

func (f *fakeConsoles) ConsoleUser(context.Context, uuid.UUID, uuid.UUID) (ConsoleUser, error) {
	return f.user, f.readErr
}

// consoleEnv is an appEnv with an identity provider over fake.
type consoleEnv struct {
	appEnv
	fake *fakeConsoles
	idp  *IdP
}

func newConsoleEnv(t *testing.T) consoleEnv {
	t.Helper()
	e := consoleEnv{appEnv: newAppEnv(t), fake: &fakeConsoles{user: ConsoleUser{Email: memberEmail, EmailVerified: true, Name: "Alice", Groups: []string{"dev", "ops"}}}}
	e.idp = NewIdP(e.svc, IdPConfig{PublicURL: idpPublicURL, WebURL: "https://ui.example.test", Keys: samlKeys(t, e.svc, samlBox(t, 1)), Access: e.fake, Users: e.fake})
	return e
}

// console inserts a resource of org with cfg as inventory stores it.
func (e consoleEnv) console(t *testing.T, org uuid.UUID, name, typ string, cfg proto.Message) uuid.UUID {
	t.Helper()
	validate := map[string]func(proto.Message) error{"gcp_console": gcpconsole.Validate, "azure_portal": azureportal.Validate}[typ]
	require.NoError(t, validate(cfg))
	js, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	return e.scalarID(t, "INSERT INTO resource (org_id, name, type, category, config) VALUES ($1, $2, $3, 'clouds', $4) RETURNING id", org, name, typ, js)
}

func (e consoleEnv) gcp(t *testing.T) uuid.UUID {
	t.Helper()
	return e.console(t, e.f.OrgID, "gcp", "gcp_console", &gcpconsolev1.Config{SpEntityId: testSP, AcsUrl: testACS})
}

func (e consoleEnv) azure(t *testing.T) uuid.UUID {
	t.Helper()
	return e.console(t, e.f.OrgID, "azure", "azure_portal", &azureportalv1.Config{TenantId: testTenant})
}

// open calls OpenConsole as p from testClient.
func (e consoleEnv) open(t *testing.T, p principal.Principal, m *werbotv1.OpenConsoleRequest) (*werbotv1.OpenConsoleResponse, error) {
	t.Helper()
	var ctx context.Context
	clientip.Middleware(nil)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { ctx = r.Context() })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
	res, err := NewAppHandler(e.svc, &fakeAccess{}, e.idp).OpenConsole(principal.With(ctx, p), connect.NewRequest(m))
	if err != nil {
		require.Nil(t, res, "a refusal carries no answer")
		return nil, err
	}
	return res.Msg, nil
}

// verify is what the service provider that trusts the published certificate
// reads of post, not older than the test.
func (e consoleEnv) verify(t *testing.T, post *werbotv1.ConsolePost) samltest.Parsed {
	t.Helper()
	require.NotNil(t, post)
	doc, err := base64.StdEncoding.DecodeString(post.GetSamlResponse())
	require.NoError(t, err)
	info, err := e.idp.Info(t.Context(), e.f.Principal(e.f.OwnerID))
	require.NoError(t, err)
	p := samltest.Verify(t, doc, parseCert(t, info.CertPEM))
	require.WithinDuration(t, time.Now(), p.IssueInstant, time.Minute)
	return p
}

// assertions is the number of audited assertions.
func (e consoleEnv) assertions(t *testing.T) int {
	t.Helper()
	return e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'idp.saml.assertion'")
}
