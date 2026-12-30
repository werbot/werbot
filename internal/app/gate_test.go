package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// clientIn is a browser with a new session of user in org.
func clientIn(t *testing.T, sys *pgxpool.Pool, org, user uuid.UUID) *http.Client {
	t.Helper()
	token := rand.Text()
	_, err := sys.Exec(t.Context(), `INSERT INTO user_session (token_hash, user_id, org_id, expires_at, idp_bound)
		VALUES (sha256($1::text::bytea), $2, $3, now() + interval '1 day', false)`, token, user, org)
	require.NoError(t, err)
	return &http.Client{Transport: headerTransport{"Cookie", "werbot_session=" + token}}
}

// lifeServer is a licensed server with the module compat and two organizations.
// The owner of B is an instance admin.
type lifeServer struct {
	base   string
	pool   *pgxpool.Pool
	sys    *pgxpool.Pool // raw test SQL runs as werbot_system
	a, b   uuid.UUID
	ownerA uuid.UUID
	inB    *http.Client // the owner of B
}

func startLifeServer(t *testing.T) *lifeServer {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	s := &lifeServer{pool: pool, sys: dbtest.SystemPool(t, pool), a: dbtest.Org(t, pool), b: dbtest.Org(t, pool)}
	s.ownerA = dbtest.User(t, pool, s.a, principal.RoleOwner)
	admin := dbtest.User(t, pool, s.b, principal.RoleOwner)
	_, err := s.sys.Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1", admin)
	require.NoError(t, err)
	s.inB = clientIn(t, s.sys, s.b, admin)
	storeLicense(t, pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))
	s.base = startLicensed(t, dbURL).api
	require.Eventually(t, func() bool {
		code, _ := compatCall(t, s.inB, s.base, "Get")
		return code == http.StatusOK
	}, licenseWait, 50*time.Millisecond)
	return s
}

// ask sends request ("<method> <path>", or a procedure) with body and returns the
// status and the body of the answer.
func (s *lifeServer) ask(t *testing.T, hc *http.Client, request, body string) (int, string) {
	t.Helper()
	method, path, ok := strings.Cut(request, " ")
	if !ok {
		method, path = http.MethodPost, request
	}
	req, err := http.NewRequestWithContext(t.Context(), method, s.base+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res.StatusCode, string(b)
}

// ok is ask that expects 200.
func (s *lifeServer) ok(t *testing.T, hc *http.Client, request, body string) string {
	t.Helper()
	code, got := s.ask(t, hc, request, body)
	require.Equal(t, http.StatusOK, code, "%s: %s", request, got)
	return got
}

// instance changes the state of A as the instance admin.
func (s *lifeServer) instance(t *testing.T, method string) {
	t.Helper()
	s.ok(t, s.inB, "/werbot.v1.InstanceService/"+method, `{"orgId": "`+s.a.String()+`"}`)
}

// TestGateCoversModules: in an organization that an instance admin suspended, the
// changing methods of modules and their plain paths are closed like those of the
// core, and so is VerifyDomain; reading goes on and no row changes. They work again
// after the suspension, and in B all the time.
func TestGateCoversModules(t *testing.T) {
	s := startLifeServer(t)
	const set, get, path = "/werbot.ee.v1.CompatService/Set", "/werbot.ee.v1.CompatService/Get", "GET /api/ee/compat/"
	const verify, domains = "/werbot.v1.OrganizationService/VerifyDomain", "/werbot.v1.OrganizationService/ListDomains"
	const create = "/werbot.v1.TeamService/CreateTeam"
	unknownDomain := `{"id": "` + uuid.NewString() + `", "name": "ops"}` // the name of the team of create
	open := func(hc *http.Client, who string) {
		t.Helper()
		for _, request := range []string{set, get, path, domains} {
			code, body := s.ask(t, hc, request, "{}")
			assert.Equal(t, http.StatusOK, code, "%s: %s: %s", who, request, body)
		}
		code, body := s.ask(t, hc, verify, unknownDomain)
		assert.Equal(t, http.StatusNotFound, code, "%s: the handler answers: %s", who, body)
	}
	before := clientIn(t, s.sys, s.a, s.ownerA)
	open(before, "A")
	open(s.inB, "B")

	s.instance(t, "SuspendOrganization")
	code, _ := s.ask(t, before, domains, "{}")
	assert.Equal(t, http.StatusUnauthorized, code, "the suspension signed everybody out")
	inA := clientIn(t, s.sys, s.a, s.ownerA)
	rows := s.digest(t, s.a)
	for _, request := range []string{get, domains} {
		s.ok(t, inA, request, "{}")
	}
	for request, want := range map[string]int{set: http.StatusBadRequest, verify: http.StatusBadRequest, create: http.StatusBadRequest, path: http.StatusForbidden, "GET /api/terminal": http.StatusForbidden} {
		code, body := s.ask(t, inA, request, unknownDomain)
		assert.Equal(t, want, code, request)
		assert.Contains(t, body, "organization suspended", request)
	}
	assert.Equal(t, rows, s.digest(t, s.a), "the rows of A")
	open(s.inB, "B while A is suspended")

	s.instance(t, "ResumeOrganization")
	open(inA, "A again")
	s.ok(t, inA, create, unknownDomain)
	assert.NotEqual(t, rows["team"], s.digest(t, s.a)["team"], "control: the digest sees a new team")
}

// TestGateExports: the owner starts an export of a suspended organization and
// downloads it, also after the owner deleted the organization, until its purge
// begins. HEAD, GET and GetExport agree: a refusal of the gate is no 403, which the
// page takes for an old second factor, and the second factor can be confirmed in
// every state. Others get nothing of a deleted organization. B has no export.
func TestGateExports(t *testing.T) {
	s := startLifeServer(t)
	member := dbtest.User(t, s.pool, s.a, principal.RoleMember)
	exec := func(sql string) {
		t.Helper()
		_, err := s.sys.Exec(t.Context(), sql, s.a)
		require.NoError(t, err)
	}
	const start, one = "/werbot.v1.OrgExportService/StartExport", "/werbot.v1.OrgExportService/GetExport"
	type export struct {
		Export struct{ ID, Status string } `json:"export"`
	}
	s.instance(t, "SuspendOrganization")
	inA := clientIn(t, s.sys, s.a, s.ownerA)
	var x export
	require.NoError(t, json.Unmarshal([]byte(s.ok(t, inA, start, "{}")), &x, json.MatchCaseInsensitiveNames(true)))
	id, link := `{"id": "`+x.Export.ID+`"}`, " /api/exports/"+x.Export.ID
	require.Eventually(t, func() bool {
		require.NoError(t, json.Unmarshal([]byte(s.ok(t, inA, one, id)), &x, json.MatchCaseInsensitiveNames(true)))
		return x.Export.Status == "ready"
	}, time.Minute, 100*time.Millisecond)
	downloaded := func(hc *http.Client, state string) {
		t.Helper()
		s.ok(t, hc, one, id)
		s.ok(t, hc, http.MethodHead+link, "")
		zr, err := gzip.NewReader(bytes.NewReader([]byte(s.ok(t, hc, http.MethodGet+link, ""))))
		require.NoError(t, err, state)
		_, err = io.Copy(io.Discard, zr) //nolint:gosec // an archive this test made
		require.NoError(t, err, state)
	}
	stepUp := func(hc *http.Client, state string) {
		t.Helper()
		_, body := s.ask(t, hc, "/werbot.v1.AuthService/BeginStepUp", "{}")
		assert.NotContains(t, body, "organization", state)
	}
	downloaded(inA, "suspended")
	stepUp(inA, "suspended")

	s.instance(t, "ResumeOrganization")
	_, body := s.ask(t, inA, "/werbot.v1.OrganizationService/RestoreOrganization", "{}")
	require.Contains(t, body, "organization is not pending deletion", "control: the handler answers")
	exec("UPDATE organization SET name = 'Acme' WHERE id = $1")
	s.ok(t, inA, "/werbot.v1.OrganizationService/DeleteOrganization", `{"confirmName": "Acme"}`)
	inA = clientIn(t, s.sys, s.a, s.ownerA)
	downloaded(inA, "pending deletion")
	stepUp(inA, "pending deletion")
	_, body = s.ask(t, inA, start, "{}")
	assert.Contains(t, body, "next export possible", "the handler answers")
	ofMember := clientIn(t, s.sys, s.a, member)
	for _, request := range []string{"/werbot.v1.TeamService/ListTeams", one} {
		_, body = s.ask(t, ofMember, request, id)
		assert.Contains(t, body, "organization pending deletion", request)
	}
	assert.Contains(t, s.ok(t, ofMember, "/werbot.v1.AuthService/GetSession", "{}"), "pending_deletion", "a member learns why")

	exec("UPDATE organization SET purge_started_at = now() WHERE id = $1")
	for request, want := range map[string]int{one: http.StatusBadRequest, start: http.StatusBadRequest, http.MethodGet + link: http.StatusConflict,
		http.MethodHead + link: http.StatusConflict, "/werbot.v1.OrganizationService/RestoreOrganization": http.StatusBadRequest} {
		code, body := s.ask(t, inA, request, id)
		assert.Equal(t, want, code, request)
		if !strings.HasPrefix(request, http.MethodHead) {
			assert.Contains(t, body, "organization is being purged", request)
		}
	}
	stepUp(inA, "purge")

	var events []string
	require.NoError(t, s.sys.QueryRow(context.WithoutCancel(t.Context()), `SELECT array_agg(action || coalesce(' ' || (data->>'organization_state'), '') ORDER BY id)
		FROM audit_event WHERE org_id = $1 AND action IN ('org_export.start', 'org_export.download')`, s.a).Scan(&events))
	assert.Equal(t, []string{"org_export.start suspended", "org_export.download", "org_export.download"}, events)
	assert.Zero(t, countRows(t, s.sys, "SELECT count(*) FROM org_export WHERE org_id = $1", s.b))
	s.ok(t, s.inB, "/werbot.v1.TeamService/CreateTeam", `{"name": "ops"}`)
}
