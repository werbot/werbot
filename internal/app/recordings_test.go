package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/cli"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
)

// verifyRig is a database and a data directory with the recordings of a
// server that does not run.
type verifyRig struct {
	pool, sys *pgxpool.Pool
	rec       *session.Recordings
	vars      map[string]string
}

func newVerifyRig(t *testing.T) *verifyRig {
	t.Helper()
	pool, url := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil) // testSecretKey
	require.NoError(t, err)
	signer, err := session.LoadSigner(t.Context(), pool, box)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	dir := t.TempDir()
	stores := orglife.NewStores(keys, recstore.NewFS(filepath.Join(dir, "recordings")), "fs", safehttp.NewStreamClient(ownBucketConnect), nil)
	vars := migrateVars(url)
	vars["WERBOT_DATA_DIR"] = dir
	return &verifyRig{pool: pool, sys: dbtest.SystemPool(t, pool), vars: vars, rec: session.NewRecordings(pool, stores, keys, signer, nil, nil)}
}

// recording is a finished recording of f of two chunks that began age ago.
func (g *verifyRig) recording(t *testing.T, f dbtest.Fixture, age time.Duration) uuid.UUID {
	t.Helper()
	m := &movedRecording{f: f, sid: f.StartSession(t, g.pool, f.MemberID), rec: g.rec, last: hashchain.Genesis()}
	require.NoError(t, m.chunk(t))
	require.NoError(t, m.chunk(t))
	require.NoError(t, m.finish(t))
	g.exec(t, "UPDATE recording SET created_at = now() - $2::interval WHERE session_id = $1", m.sid, age)
	return m.sid
}

func (g *verifyRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	tag, err := g.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected(), sql)
}

// objects are the files of the recording of sid in the data directory.
func (g *verifyRig) objects(t *testing.T, sid uuid.UUID) (chunks []string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(g.vars["WERBOT_DATA_DIR"], func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(path, sid.String()) && !strings.Contains(d.Name(), "manifest") {
			chunks = append(chunks, path)
		}
		return err
	}))
	require.Len(t, chunks, 2)
	return chunks
}

func (g *verifyRig) run(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	e := cli.Env{Getenv: env(g.vars), Stdout: &out, Stderr: &errOut}
	err = cli.Execute(t.Context(), NewRootCommand(e, Options{}), append([]string{"recordings", "verify"}, args...))
	return out.String(), errOut.String(), err
}

// report runs the command with --json and reads its answer.
func (g *verifyRig) report(t *testing.T, args ...string) (r verifyReport, err error) {
	t.Helper()
	out, _, err := g.run(t, append(args, "--json")...)
	require.NoError(t, json.Unmarshal([]byte(out), &r), out)
	return r, err
}

// rows are the rows that a command that writes would change.
func (g *verifyRig) rows(t *testing.T) (state string) {
	t.Helper()
	require.NoError(t, g.sys.QueryRow(t.Context(), `SELECT concat_ws(' ',
		(SELECT md5(string_agg(r::text, '' ORDER BY session_id)) FROM recording r), (SELECT md5(string_agg(s::text, '' ORDER BY id)) FROM session s),
		(SELECT count(*) FROM audit_event), (SELECT count(*) FROM river_job), (SELECT count(*) FROM signing_key), (SELECT count(*) FROM org_key))`).Scan(&state))
	return state
}

// TestRecordingsVerify: two organizations, each broken recording is named with
// its own reason, the own bucket is only counted, and nothing is written.
func TestRecordingsVerify(t *testing.T) {
	t.Parallel()
	g := newVerifyRig(t)
	a, b := dbtest.Seed(t, g.pool), dbtest.Seed(t, g.pool)
	g.recording(t, a, time.Hour)
	good := g.recording(t, b, 2*time.Hour)
	out, errOut, err := g.run(t, "--json")
	require.NoError(t, err)
	assert.Equal(t, `{"checked":2,"verified":2,"skipped_own_storage":0,"end_unknown":0,"failed":[]}`+"\n", out)
	assert.Empty(t, errOut)
	out, _, err = g.run(t)
	require.NoError(t, err)
	assert.Equal(t, "checked 2, verified 2, broken 0, not checked in own storage 0, end unknown 0\n", out)

	changed, missing, unsigned, elsewhere := g.recording(t, b, 3*time.Hour), g.recording(t, a, 4*time.Hour), g.recording(t, a, 5*time.Hour), g.recording(t, a, 6*time.Hour)
	file := g.objects(t, changed)[1]
	raw, err := os.ReadFile(file) //nolint:gosec // a file of this test
	require.NoError(t, err)
	raw[len(raw)-1] ^= 1
	require.NoError(t, os.WriteFile(file, raw, 0o600)) //nolint:gosec // a file of this test
	require.NoError(t, os.Remove(g.objects(t, missing)[0]))
	g.exec(t, "UPDATE recording SET manifest_signature = set_byte(manifest_signature, 0, get_byte(manifest_signature, 0) # 1) WHERE session_id = $1", unsigned)
	g.exec(t, "UPDATE recording SET store = 's3' WHERE session_id = $1", elsewhere)
	own := g.recording(t, b, time.Minute)
	g.exec(t, "UPDATE recording SET store = 'org:' || repeat('a', 32) WHERE session_id = $1", own)

	before := g.rows(t)
	out, errOut, err = g.run(t, "--json")
	require.EqualError(t, err, "4 of 6 recordings are broken")
	failure := func(f dbtest.Fixture, sid uuid.UUID, reason string) string {
		return fmt.Sprintf(`{"org_id":"%s","session_id":"%s","reason":"%s"}`, f.OrgID, sid, reason)
	}
	assert.Equal(t, `{"checked":6,"verified":2,"skipped_own_storage":1,"end_unknown":0,"failed":[`+strings.Join([]string{failure(b, changed, "chain_mismatch"),
		failure(a, missing, "chunk_missing"), failure(a, unsigned, "signature_invalid"), failure(a, elsewhere, "unavailable")}, ",")+"]}\n", out)
	assert.Contains(t, errOut, elsewhere.String(), "the cause of unavailable")
	assert.NotContains(t, errOut, good.String())
	out, _, err = g.run(t)
	require.Error(t, err)
	assert.Contains(t, out, fmt.Sprintf("checked 6, verified 2, broken 4, not checked in own storage 1, end unknown 0\nbroken: organization %s, session %s: chain_mismatch\n", b.OrgID, changed))
	r, err := g.report(t, "--limit", "1")
	require.NoError(t, err, "the own bucket is the newest and takes no place of the limit")
	assert.Equal(t, verifyReport{Checked: 1, Verified: 1, SkippedOwnStorage: 1, Failed: []verifyFailure{}}, r)
	assert.Equal(t, before, g.rows(t), "nothing written")
}

// TestVerifyReportCheck: a recording deleted since it was listed counts
// nowhere, a session that cannot be read is an unavailable recording and not the end of
// the command, and a stop of the command is not a broken recording.
func TestVerifyReportCheck(t *testing.T) {
	t.Parallel()
	g := newVerifyRig(t)
	a := dbtest.Seed(t, g.pool)
	good := g.recording(t, a, time.Hour)
	var v verifyReport
	svc := session.New(g.pool)
	require.NoError(t, v.check(t.Context(), svc, g.rec, verifyFailure{OrgID: a.OrgID, SessionID: uuid.New()}, slog.Default()))
	assert.Equal(t, verifyReport{}, v)
	closed, err := pgxpool.NewWithConfig(t.Context(), g.pool.Config())
	require.NoError(t, err)
	closed.Close()
	var unread verifyReport
	require.NoError(t, unread.check(t.Context(), session.New(closed), g.rec, verifyFailure{OrgID: a.OrgID, SessionID: good}, slog.Default()))
	assert.Equal(t, verifyReport{Checked: 1, Failed: []verifyFailure{{a.OrgID, good, "unavailable"}}}, unread)
	stopped, stop := context.WithCancel(t.Context())
	stop()
	require.ErrorIs(t, v.check(stopped, svc, g.rec, verifyFailure{OrgID: a.OrgID, SessionID: good}, slog.Default()), context.Canceled)
	assert.Equal(t, verifyReport{}, v)
	require.NoError(t, v.check(t.Context(), svc, g.rec, verifyFailure{OrgID: a.OrgID, SessionID: good}, slog.Default()))
	assert.Equal(t, verifyReport{Checked: 1, Verified: 1}, v)
}

// TestRecordingsVerifyEndUnknown: a good recording whose gateway never reported the end, or
// could not keep it, is counted on its own, and the command succeeds.
func TestRecordingsVerifyEndUnknown(t *testing.T) {
	t.Parallel()
	g := newVerifyRig(t)
	a := dbtest.Seed(t, g.pool)
	g.recording(t, a, time.Hour)
	for _, reason := range []string{"gateway_lost", "recording_unavailable"} {
		g.exec(t, "UPDATE session SET ended_at = now(), end_reason = $2 WHERE id = $1", g.recording(t, a, 2*time.Hour), reason)
	}
	r, err := g.report(t)
	require.NoError(t, err)
	assert.Equal(t, verifyReport{Checked: 3, Verified: 3, EndUnknown: 2, Failed: []verifyFailure{}}, r)
	out, _, err := g.run(t)
	require.NoError(t, err)
	assert.Equal(t, "checked 3, verified 3, broken 0, not checked in own storage 0, end unknown 2\n", out)
}

// TestRecordingsVerifyChoice: the newest first, --since by the beginning of
// the recording, and nothing that is not finished or is being deleted.
func TestRecordingsVerifyChoice(t *testing.T) {
	t.Parallel()
	g := newVerifyRig(t)
	a, b := dbtest.Seed(t, g.pool), dbtest.Seed(t, g.pool)
	g.recording(t, a, 71*time.Hour)
	old := g.recording(t, a, 73*time.Hour)
	require.NoError(t, os.Remove(g.objects(t, old)[0]))

	r, err := g.report(t, "--since", "72h")
	require.NoError(t, err)
	assert.Equal(t, verifyReport{Checked: 1, Verified: 1, Failed: []verifyFailure{}}, r)
	r, err = g.report(t)
	require.Error(t, err, "positive control: without --since the old one is read")
	assert.Equal(t, []verifyFailure{{a.OrgID, old, "chunk_missing"}}, r.Failed)
	r, err = g.report(t, "--limit", "1")
	require.NoError(t, err, "the newest is good")
	assert.Equal(t, 1, r.Checked)
	r, err = g.report(t, "--since", "1h")
	require.NoError(t, err)
	assert.Equal(t, verifyReport{Failed: []verifyFailure{}}, r, "nothing to check is no failure")

	deleting := g.recording(t, a, time.Hour)
	purged := g.recording(t, b, time.Hour)
	g.exec(t, "UPDATE recording SET store = 'org:' || repeat('a', 32) WHERE session_id = $1", g.recording(t, b, time.Hour))
	running := &movedRecording{f: a, sid: a.StartSession(t, g.pool, a.MemberID), rec: g.rec, last: hashchain.Genesis()}
	require.NoError(t, running.chunk(t))
	for _, sid := range []uuid.UUID{deleting, purged} {
		require.NoError(t, os.Remove(g.objects(t, sid)[0]))
	}
	r, err = g.report(t, "--since", "72h")
	require.Error(t, err, "positive control: before the marks both are broken")
	assert.Len(t, r.Failed, 2)
	assert.Equal(t, 1, r.SkippedOwnStorage)
	g.exec(t, "UPDATE recording SET deleting_at = now() WHERE session_id = $1", deleting)
	g.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now(), purge_started_at = now() WHERE id = $1", b.OrgID)
	r, err = g.report(t, "--since", "72h")
	require.NoError(t, err)
	assert.Equal(t, verifyReport{Checked: 1, Verified: 1, Failed: []verifyFailure{}}, r)

	for _, args := range [][]string{{"--limit", "0"}, {"--limit", "10001"}, {"--since", "0s"}, {"--since", "-1h"}} {
		out, _, err := g.run(t, append(args, "--json")...)
		require.ErrorContains(t, err, args[0]+": ")
		assert.Empty(t, out)
	}
}

// TestRecordingsVerifyNoSigningKey: without the signing key the command fails
// and creates none, with a wrong secret key it fails too.
func TestRecordingsVerifyNoSigningKey(t *testing.T) {
	t.Parallel()
	g := newVerifyRig(t)
	g.recording(t, dbtest.Seed(t, g.pool), time.Hour)
	secret := g.vars["WERBOT_SECRET_KEY"]
	g.vars["WERBOT_SECRET_KEY"] = "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI="
	out, _, err := g.run(t, "--json")
	require.ErrorContains(t, err, "read signing key: ")
	assert.Empty(t, out)
	g.vars["WERBOT_SECRET_KEY"] = secret
	_, err = g.report(t)
	require.NoError(t, err, "positive control")

	g.exec(t, "DELETE FROM signing_key")
	before := g.rows(t)
	out, _, err = g.run(t, "--json")
	require.EqualError(t, err, "read signing key: the database has none, the first start of the server creates it")
	assert.Empty(t, out)
	assert.Equal(t, before, g.rows(t))
}
