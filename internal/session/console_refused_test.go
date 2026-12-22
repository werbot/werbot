package session

import (
	"errors"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gcpconsolev1 "github.com/werbot/werbot/gen/werbot/connector/gcp_console/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/console"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// opened opens the console id as p, the positive control of a refusal, and
// returns the number of audited assertions after it.
func (e consoleEnv) opened(t *testing.T, p principal.Principal, id uuid.UUID) int {
	t.Helper()
	res, err := e.open(t, p, &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	require.NoError(t, err, "positive control")
	e.verify(t, res.GetPost())
	return e.assertions(t)
}

// The refusal of the access rule is the answer; a resource that is no console
// does not show. Nothing is signed or audited.
func TestOpenConsoleDenied(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.gcp(t)
	before := e.opened(t, e.browser(), id)

	unreadable := e.scalarID(t, `INSERT INTO resource (org_id, name, type, category, config)
		VALUES ($1, 'damaged', 'gcp_console', 'clouds', '{"spEntityId": 4242424242}') RETURNING id`, e.f.OrgID)
	_, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: unreadable.String()})
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), "with access: a config that cannot be read")
	assert.False(t, strings.Contains(errorChain(err), "4242424242"), "the error shows the config")

	e.fake.refusal = apperr.ErrNotFound
	for _, resource := range []uuid.UUID{id, e.azure(t), unreadable} {
		_, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: resource.String()})
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no access")
	}
	e.fake.refusal = errors.New("policy backend detail")
	_, err = e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), "a rule that cannot decide refuses")
	assert.NotContains(t, err.Error(), "detail")

	e.fake.refusal = nil
	for name, resource := range map[string]uuid.UUID{"a site": e.site, "an ssh host": e.f.ResourceID, "nothing": uuid.New()} {
		_, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: resource.String()})
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), name)
	}
	assert.Equal(t, before, e.assertions(t))
}

// A console of another organization does not show, whatever the access rule says.
func TestOpenConsoleCrossOrg(t *testing.T) {
	e := newConsoleEnv(t)
	before := e.opened(t, e.browser(), e.gcp(t))
	other := dbtest.Seed(t, e.pool)
	foreign := e.console(t, other.OrgID, "gcp", "gcp_console", &gcpconsolev1.Config{SpEntityId: testSP, AcsUrl: testACS})
	_, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: foreign.String()})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	assert.Equal(t, before, e.assertions(t))
	assert.Empty(t, e.samlRow(t, other.OrgID), "no key for the other organization")
}

// Only a browser session opens a console: a CLI token, an agent's run token
// and a call without a principal do not.
func TestOpenConsoleBrowserOnly(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.gcp(t)
	before := e.opened(t, e.browser(), id)
	asked := len(e.fake.asked)

	cli := e.f.Principal(e.f.MemberID)
	cli.AuthMethod, cli.CLISessionID = principal.AuthMethodOAuth, e.cliSession(t, e.f.MemberID)
	method, session := e.browser(), e.browser()
	method.AuthMethod, session.SessionID = principal.AuthMethodOAuth, uuid.Nil
	for name, p := range map[string]principal.Principal{"cli": cli, "agent": agentOf(e.browser()), "another method": method, "no session": session} {
		_, err := e.open(t, p, &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), name)
	}
	_, err := NewAppHandler(e.svc, &fakeAccess{}, e.idp).OpenConsole(t.Context(), connect.NewRequest(&werbotv1.OpenConsoleRequest{ResourceId: id.String()}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.Len(t, e.fake.asked, asked)
	assert.Equal(t, before, e.assertions(t))
}

// The browser session must be live and of the caller in the organization.
func TestOpenConsoleLiveSession(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.gcp(t)
	before := e.opened(t, e.browser(), id)
	refused := func(why string, p principal.Principal) {
		t.Helper()
		_, err := e.open(t, p, &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), why)
		assert.Equal(t, before, e.assertions(t), why)
	}
	admin := e.browser()
	admin.UserID = e.f.AdminID
	refused("a session of another user", admin)

	other := dbtest.Seed(t, e.pool)
	e.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", other.OrgID, e.f.MemberID)
	foreign := e.browser()
	foreign.SessionID = e.scalarID(t, `INSERT INTO user_session (token_hash, user_id, org_id, expires_at)
		VALUES (sha256(gen_random_uuid()::text::bytea), $1, $2, now() + interval '1 day') RETURNING id`, e.f.MemberID, other.OrgID)
	refused("the caller's session in another organization", foreign)

	e.exec(t, "UPDATE user_session SET expires_at = now() WHERE id = $1", e.userSession)
	refused("an expired session", e.browser())
	e.exec(t, "DELETE FROM user_session WHERE id = $1", e.userSession)
	refused("a session that ended", e.browser())
}

// The id and the RelayState of a request are checked, and a user without an
// email gets no assertion that names one.
func TestOpenConsoleInput(t *testing.T) {
	e := newConsoleEnv(t)
	id := e.gcp(t).String()
	_, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id, InResponseTo: "_" + strings.Repeat("a", 255), RelayState: strings.Repeat("s", 2048)})
	require.NoError(t, err, "positive control: the longest values")
	mail := e.console(t, e.f.OrgID, "mail", "gcp_console", &gcpconsolev1.Config{SpEntityId: testSP, AcsUrl: testACS, NameIdFormat: console.NameIDEmail})
	before := e.opened(t, e.browser(), mail)

	for name, m := range map[string]*werbotv1.OpenConsoleRequest{
		"no resource id":                   {ResourceId: "gcp"},
		"an id with a wrong start":         {ResourceId: id, InResponseTo: "1a"},
		"an id with a wrong character":     {ResourceId: id, InResponseTo: "_a b"},
		"a long id":                        {ResourceId: id, InResponseTo: "_" + strings.Repeat("a", 256)},
		"a RelayState without a request":   {ResourceId: id, RelayState: "x"},
		"a long RelayState":                {ResourceId: id, InResponseTo: "_a", RelayState: strings.Repeat("s", 2049)},
		"a RelayState that is not ASCII":   {ResourceId: id, InResponseTo: "_a", RelayState: "é"},
		"a RelayState with a control byte": {ResourceId: id, InResponseTo: "_a", RelayState: "a\nb"},
	} {
		_, err := e.open(t, e.browser(), m)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), name)
	}
	e.fake.user.Email = ""
	_, err = e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: mail.String()})
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.ErrorContains(t, err, "user has no email")
	assert.Equal(t, before, e.assertions(t))

	assert.NoError(t, protovalidate.Validate(&werbotv1.OpenConsoleRequest{ResourceId: id}))
	for _, m := range []*werbotv1.OpenConsoleRequest{{}, {ResourceId: id, InResponseTo: strings.Repeat("a", 257)}, {ResourceId: id, RelayState: strings.Repeat("a", 2049)}} {
		assert.Error(t, protovalidate.Validate(m))
	}
}

// A name that XML cannot carry opens nothing: the answer is a fixed text, the
// log names the resource and the user only.
func TestOpenConsoleUnwritableName(t *testing.T) {
	logs := captureLogs(t)
	e := newConsoleEnv(t)
	id := e.gcp(t)
	before := e.opened(t, e.browser(), id)
	e.fake.user.Groups = []string{"marker\x01team"}
	_, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.ErrorContains(t, err, "has a character that SAML does not allow")
	assert.Equal(t, before, e.assertions(t))
	assert.Contains(t, logs.String(), id.String())
	assert.Contains(t, logs.String(), e.f.MemberID.String())
	for _, text := range []string{errorChain(err), logs.String()} {
		assert.False(t, strings.Contains(text, "marker") || strings.Contains(text, memberEmail), "a value of the user is shown")
	}
}

// Without its audit event there is no assertion, and neither the assertion nor
// the key reaches a log, an error or an audit event.
func TestOpenConsoleKeepsSecrets(t *testing.T) {
	logs := captureLogs(t)
	e := newConsoleEnv(t)
	id := e.gcp(t)
	res, err := e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	require.NoError(t, err, "positive control")
	key, err := e.idp.Key(t.Context(), e.f.OrgID)
	require.NoError(t, err)

	e.exec(t, "ALTER TABLE audit_event ADD CONSTRAINT no_assertion CHECK (action <> 'idp.saml.assertion') NOT VALID")
	_, err = e.open(t, e.browser(), &werbotv1.OpenConsoleRequest{ResourceId: id.String()})
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err), "an assertion that is not audited is not given")
	var events string
	require.NoError(t, e.pool.QueryRow(t.Context(), "SELECT string_agg(a::text, E'\\n') FROM audit_event a").Scan(&events))
	require.Contains(t, events, "idp.saml.assertion")
	for name, text := range map[string]string{"the log": logs.String(), "the error": errorChain(err), "the audit": events} {
		assert.False(t, strings.Contains(text, res.GetPost().GetSamlResponse()[:200]) || strings.Contains(text, "<saml:") || strings.Contains(text, "PHNhbWxw"),
			"%s shows an assertion", name)
		assert.False(t, showsKey(t, key, text), "%s shows the key", name)
	}
}
