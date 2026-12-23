package tenancy

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// The exports: both organizations have an old one, and an export and its archive
// are only for the owner of the organization, in the browser.
func init() {
	Case("/werbot.v1.OrgExportService/ListExports", spec{answer: func(t testing.TB, e Env, body string) {
		assert.Contains(t, body, e.A.Export.String(), "control: A's export")
		assert.NotContains(t, body, e.B.Export.String())
	}}.run)
	Case("/werbot.v1.OrgExportService/GetExport", func(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
		spec{seed: func(_ testing.TB, _ Env, tn werbottest.Tenant, _ bool) map[string]uuid.UUID {
			return map[string]uuid.UUID{"OrgExportService.id": tn.Export}
		}}.run(t, e, m)
		hc := e.Srv.ClientAs(t, e.A, e.A.Owner)
		before := Digest(t, e.Srv.Pool, e.B.ID)
		for _, method := range []string{http.MethodHead, http.MethodGet} {
			assert.Equal(t, http.StatusNotFound, download(t, hc, e.Srv, method, e.B.Export, nil), method)
		}
		assert.Equal(t, http.StatusOK, download(t, hc, e.Srv, http.MethodHead, e.A.Export, nil), "control: the archive of A")
		assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
	})
	Case("/werbot.v1.OrgExportService/StartExport", startExport)
}

// startExport: the new export of B does not count for A. A, which never had an
// export or a data key, gets one, with a fresh second factor, and its archive names A
// and not B; then it has to wait for a day.
func startExport(t *testing.T, e Env, m protoreflect.MethodDescriptor) {
	t.Helper()
	sql := func(sql string, args ...any) {
		t.Helper()
		_, err := e.Srv.Pool.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	sql(`INSERT INTO org_export (org_id, status, store, enc_key, object_key, expires_at) VALUES ($1, 'ready', 'fs', 'org:00000000', 'x', now() + interval '7 days')`, e.B.ID)
	sql("DELETE FROM org_export WHERE org_id = $1", e.A.ID) // ready without a key: that would count as lost
	before := Digest(t, e.Srv.Pool, e.B.ID)
	hc := e.Srv.ClientAs(t, e.A, e.A.Owner)
	start := func() outcome {
		return call(t, e.Srv, probe{as: func(testing.TB) *http.Client { return hc }}, m, request(t, m, "", nil))
	}
	sql("UPDATE user_session SET mfa_at = now() - interval '6 minutes' WHERE user_id = $1", e.A.Owner)
	assert.EqualError(t, start().err, "permission_denied: mfa required")
	sql("UPDATE user_session SET mfa_at = now() WHERE user_id = $1", e.A.Owner)
	got := start()
	require.NoError(t, got.err)
	require.NoError(t, attackErr(got, traceOf(e)))
	var answer struct{ Export struct{ ID uuid.UUID } }
	require.NoError(t, json.Unmarshal([]byte(got.body), &answer))

	id := answer.Export.ID
	require.Eventually(t, func() bool { return download(t, hc, e.Srv, http.MethodHead, id, nil) == http.StatusOK }, time.Minute, 100*time.Millisecond)
	err := start().err
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	assert.ErrorContains(t, err, "next export possible at ")
	files := map[string]string{}
	require.Equal(t, http.StatusOK, download(t, hc, e.Srv, http.MethodGet, id, files))
	assert.Contains(t, files["manifest.json"], e.A.ID.String())
	assert.Contains(t, files["tables/organization.ndjson"], e.A.Name)
	b := traceOf(e)
	for name, content := range files {
		require.NoError(t, attackErr(outcome{body: content}, b), name)
	}
	for name, hc := range map[string]*http.Client{"token of the owner": e.Srv.BearerAs(t, e.A, e.A.Owner, uuid.Nil),
		"agent": e.Srv.BearerAs(t, e.A, e.A.Member, e.A.AgentRun), "admin": e.Srv.ClientAs(t, e.A, e.A.Admin), "member": e.Srv.ClientAs(t, e.A, e.A.Member)} {
		assert.Equal(t, http.StatusForbidden, download(t, hc, e.Srv, http.MethodGet, id, nil), name)
	}
	exportFactor(t, e, hc, id, func() connect.Code { return connect.CodeOf(start().err) })
	assert.NoError(t, Changed(before, Digest(t, e.Srv.Pool, e.B.ID)))
	assert.Equal(t, http.StatusNotFound, download(t, e.Srv.ClientAs(t, e.B, e.B.Owner), e.Srv, http.MethodGet, id, nil), "the owner of B")
}

// exportFactor: the download of the export id of A asks for the second factor as
// the start of an export does. start is the code of one more start: too soon when
// it passed the check. A loses its factor.
func exportFactor(t *testing.T, e Env, hc *http.Client, id uuid.UUID, start func() connect.Code) {
	t.Helper()
	for _, c := range []struct {
		name, sql string
		status    int
		start     connect.Code
	}{
		{"fresh factor", "UPDATE user_session SET mfa_at = now() WHERE user_id = $1", http.StatusOK, connect.CodeResourceExhausted},
		{"old factor", "UPDATE user_session SET mfa_at = now() - interval '6 minutes' WHERE user_id = $1", http.StatusForbidden, connect.CodePermissionDenied},
		{"no factor", "DELETE FROM webauthn_credential WHERE user_id = $1", http.StatusOK, connect.CodeResourceExhausted},
		{"no factor, one is required", "UPDATE org_setting SET require_mfa = 'admins' WHERE org_id = (SELECT org_id FROM membership WHERE user_id = $1)",
			http.StatusForbidden, connect.CodePermissionDenied},
	} {
		tag, err := e.Srv.Pool.Exec(t.Context(), c.sql, e.A.Owner)
		require.NoError(t, err)
		require.Positive(t, tag.RowsAffected(), c.name)
		for _, method := range []string{http.MethodHead, http.MethodGet} {
			assert.Equal(t, c.status, download(t, hc, e.Srv, method, id, nil), "%s: %s", c.name, method)
		}
		assert.Equal(t, c.start, start(), c.name)
	}
}

// download asks for the archive of the export id and returns the status; files
// gets what a good answer has.
func download(t testing.TB, hc *http.Client, srv *werbottest.Server, method string, id uuid.UUID, files map[string]string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), method, srv.URL+"/api/exports/"+id.String(), nil)
	require.NoError(t, err)
	res, err := hc.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	if files == nil || res.StatusCode != http.StatusOK {
		return res.StatusCode
	}
	zr, err := gzip.NewReader(res.Body)
	require.NoError(t, err)
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return res.StatusCode
		}
		require.NoError(t, err)
		content, err := io.ReadAll(tr)
		require.NoError(t, err)
		files[h.Name] = string(content)
	}
}
