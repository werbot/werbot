package session

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	azureportalv1 "github.com/werbot/werbot/gen/werbot/connector/azure_portal/v1"
	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/platform/apperr"
)

const unverifiedText = `your email is not verified: use "Forgot password?" on the sign-in page once, ` +
	`or sign in through an identity provider that verifies it: failed precondition`

// asks are the two ways to open the console id: from Werbot and with the
// request of a cloud.
func asks(id uuid.UUID) map[string]*werbotv1.OpenConsoleRequest {
	return map[string]*werbotv1.OpenConsoleRequest{
		"from Werbot":    {ResourceId: id.String()},
		"from the cloud": {ResourceId: id.String(), InResponseTo: "_r1"},
	}
}

// refusedText expects the code and the exact text for both ways to open id.
func (e consoleEnv) refusedText(t *testing.T, id uuid.UUID, code connect.Code, text, why string) {
	t.Helper()
	for way, m := range asks(id) {
		_, err := e.open(t, e.browser(), m)
		ce, ok := errors.AsType[*connect.Error](err)
		if assert.True(t, ok, "%s, %s", why, way) {
			assert.Equal(t, code, ce.Code(), "%s, %s", why, way)
			assert.Equal(t, text, ce.Message(), "%s, %s", why, way)
		}
	}
}

// A console that names people by email opens only with a verified one: Azure
// with every config, any other with the emailAddress format. The refusal comes
// before the address of the portal and before the signing key.
func TestOpenConsoleVerifiedEmail(t *testing.T) {
	e := newConsoleEnv(t)
	gcp := func(format string) proto.Message {
		return &gcpconsolev1.Config{SpEntityId: testSP, AcsUrl: testACS, NameIdFormat: format}
	}
	azure := func(format string) proto.Message {
		return &azureportalv1.Config{TenantId: testTenant, NameIdFormat: format}
	}
	cases := map[string]struct {
		typ   string
		cfg   proto.Message
		email bool // the email has to be verified
	}{
		"gcp-default":          {"gcp_console", gcp(""), false},
		"gcp-persistent":       {"gcp_console", gcp(console.NameIDPersistent), false},
		"gcp-unspecified":      {"gcp_console", gcp(console.NameIDUnspecified), false},
		"gcp-email":            {"gcp_console", gcp(console.NameIDEmail), true},
		"azure-default":        {"azure_portal", azure(""), true},
		"azure-persistent":     {"azure_portal", azure(console.NameIDPersistent), true},
		"azure-unspecified":    {"azure_portal", azure(console.NameIDUnspecified), true},
		"azure-email":          {"azure_portal", azure(console.NameIDEmail), true},
		"azure-without-claims": {"azure_portal", &azureportalv1.Config{TenantId: testTenant, Attributes: map[string]string{"u": "user_id"}}, true},
	}
	ids := map[string]uuid.UUID{}
	e.fake.user.EmailVerified = false
	for name, c := range cases {
		ids[name] = e.console(t, e.f.OrgID, name, c.typ, c.cfg)
		if c.email {
			e.refusedText(t, ids[name], connect.CodeFailedPrecondition, unverifiedText, name)
		}
	}
	assert.Zero(t, e.assertions(t))
	assert.Empty(t, e.samlRow(t, e.f.OrgID), "a refusal makes no signing key")

	for _, verified := range []bool{false, true} { // the same browser session throughout
		e.fake.user.EmailVerified = verified
		for name, c := range cases {
			for way, m := range asks(ids[name]) {
				if _, err := e.open(t, e.browser(), m); verified || !c.email {
					assert.NoError(t, err, "%s, %s, verified: %t", name, way, verified)
				}
			}
		}
	}
}

// Whoever may not use the console learns nothing of the rule, and a user that
// cannot be read opens nothing, the address of the portal included.
func TestOpenConsoleEmailUnknown(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.azure(t)
	before := e.assertions(t)
	for _, m := range asks(id) {
		_, err := e.open(t, e.browser(), m)
		require.NoError(t, err, "positive control")
	}
	require.Equal(t, before+1, e.assertions(t))

	e.fake.readErr = errors.New("user backend detail") // beside a verified user
	e.refusedText(t, id, connect.CodeInternal, "internal error", "a user that cannot be read")
	e.fake.readErr, e.fake.user.EmailVerified, e.fake.refusal = nil, false, apperr.ErrNotFound
	e.refusedText(t, id, connect.CodeNotFound, apperr.ErrNotFound.Error(), "no access")
	assert.Equal(t, before+1, e.assertions(t))
}
