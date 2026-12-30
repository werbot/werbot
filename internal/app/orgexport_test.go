package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/hashchain"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// segmentsOpened opens a stored export as the format is described, not with the
// code that wrote it: segments of nonce(12), at most 1 MiB and tag(16), each
// bound to the export, its number, the end and the tag before it.
func segmentsOpened(t *testing.T, a cipher.AEAD, id uuid.UUID, stored []byte) []byte {
	t.Helper()
	const whole = 12 + 1<<20 + 16
	var plain []byte
	prev := make([]byte, 16)
	for seq := uint64(0); len(stored) > 0; seq++ {
		n := min(whole, len(stored))
		aad := append(binary.BigEndian.AppendUint64(bytes.Clone(id[:]), seq), 0)
		if n == len(stored) {
			aad[len(aad)-1] = 1
		}
		var err error
		plain, err = a.Open(plain, nil, stored[:n], append(aad, prev...))
		require.NoError(t, err)
		prev, stored = stored[n-16:n], stored[n:]
	}
	return plain
}

func untarred(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	require.NoError(t, err)
	files := map[string][]byte{}
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		require.NoError(t, err)
		files[h.Name], err = io.ReadAll(tr)
		require.NoError(t, err)
	}
}

// TestOrgExportOfRecordings: the export of an organization has the recordings as
// their gateways sent them, from its own bucket and from the storage before it,
// and each can be checked without Werbot. A damaged one and one with a missing
// chunk are listed, and so is one that never got a chunk. Nothing is of the other organization.
func TestOrgExportOfRecordings(t *testing.T) {
	pool, _ := dbtest.New(t)
	box, err := secretbox.New(bytes.Repeat([]byte{1}, 32), nil)
	require.NoError(t, err)
	signer, err := session.LoadSigner(t.Context(), pool, box)
	require.NoError(t, err)
	keys, err := orgkey.New(t.Context(), pool, box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	bucket := fakes3.New(t)
	front := httptest.NewTLSServer(bucket.Config.Handler)
	t.Cleanup(front.Close)
	stores := orglife.NewStores(keys, recstore.NewFS(t.TempDir()), "fs", front.Client(), func(context.Context, uuid.UUID) error { return nil })
	rec := session.NewRecordings(pool, stores, keys, signer, nil, nil)
	record := func(f dbtest.Fixture, chunks int) *movedRecording {
		t.Helper()
		m := &movedRecording{f: f, sid: f.StartSession(t, pool, f.MemberID), rec: rec, last: hashchain.Genesis()}
		for range chunks {
			require.NoError(t, m.chunk(t))
		}
		require.NoError(t, m.finish(t))
		return m
	}
	a, b := dbtest.Seed(t, pool), dbtest.Seed(t, pool)
	before, ofB := record(a, 2), record(b, 1)
	_, err = orglife.NewStorage(pool, stores).Set(principal.With(t.Context(), a.Principal(a.OwnerID)),
		orglife.StorageSettings{Endpoint: front.URL, Bucket: fakes3.Bucket, AccessKey: "AK"}, "secret")
	require.NoError(t, err)
	own, damaged, missing := record(a, 3), record(a, 2), record(a, 2)
	sys := dbtest.SystemPool(t, pool)
	change := func(m *movedRecording, chunk int, version string) {
		t.Helper()
		_, err := sys.Exec(t.Context(), "UPDATE recording SET chunk_versions[$2] = $3 WHERE session_id = $1", m.sid, chunk, version)
		require.NoError(t, err)
	}
	kind, err := stores.Current(t.Context(), a.OrgID)
	require.NoError(t, err)
	store, err := stores.For(t.Context(), a.OrgID, kind, 1)
	require.NoError(t, err)
	other, err := store.Put(t.Context(), a.OrgID, damaged.sid, 1, []byte("another"))
	require.NoError(t, err)
	change(damaged, 2, other)
	change(missing, 1, "99")
	silent := a.StartSession(t, pool, a.MemberID) // its gateway was lost after the start
	_, err = sys.Exec(t.Context(), "WITH r AS (UPDATE resource SET type = 'postgres' WHERE org_id = $1) UPDATE session SET kind = 'stream' WHERE id = $2", a.OrgID, silent)
	require.NoError(t, err)
	require.NoError(t, rec.Begin(t.Context(), a.OrgID, silent))
	tag, err := sys.Exec(t.Context(), `UPDATE session SET ended_at = now(), end_reason = 'lost'
		WHERE id = (SELECT session_id FROM recording WHERE session_id = $1 AND chunks = 0 AND final_hash IS NULL)`, silent)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected(), "a query log has its row before its first chunk")

	args := orglife.ExportArgs{Org: a.OrgID}
	require.NoError(t, sys.QueryRow(t.Context(), "INSERT INTO org_export (org_id, requested_by) VALUES ($1, $2) RETURNING id", a.OrgID, a.OwnerID).Scan(&args.ExportID))
	require.NoError(t, orglife.NewExports(pool, keys, stores, rec, t.TempDir(), slog.New(slog.DiscardHandler)).
		Work(t.Context(), &river.Job[orglife.ExportArgs]{JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 5, Queue: jobs.QueueOrgExportOwn}, Args: args}))

	stored := bucket.Find(a.OrgID.String()+"/exports/"+args.ExportID.String()+"/export.tar.gz", "")
	require.NotNil(t, stored)
	aead, _, err := keys.OpenAEAD(t.Context(), a.OrgID, orgkey.PurposeExport, args.ExportID)
	require.NoError(t, err)
	files := untarred(t, segmentsOpened(t, aead, args.ExportID, stored.Body))
	var m orglife.ExportManifest
	require.NoError(t, json.Unmarshal(files["manifest.json"], &m))
	assert.False(t, m.Complete)
	assert.ElementsMatch(t, []orglife.SkippedRecording{{SessionID: damaged.sid, Reason: orglife.SkipChainMismatch},
		{SessionID: missing.sid, Reason: orglife.SkipChunkMissing}, {SessionID: silent, Reason: orglife.SkipNotFinished}}, m.SkippedRecordings)
	for _, r := range []*movedRecording{before, own} {
		dir := "recordings/" + r.sid.String() + "/"
		last := hashchain.Genesis()
		for i := range r.seq {
			last = hashchain.Next(last, files[fmt.Sprintf("%s%08d.gz", dir, i)])
		}
		assert.Equal(t, r.last, last)
		body, err := rec.ManifestBody(t.Context(), a.OrgID, r.sid)
		require.NoError(t, err)
		assert.Equal(t, body, files[dir+"manifest.json"])
	}
	for name, content := range files {
		assert.NotContains(t, name+string(content), ofB.sid.String())
	}
}
