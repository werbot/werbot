package session

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk/recordings"
)

var errEmptyFilter = errors.New("recordings: empty filter")

// Find returns the finished recordings of orgID that match f, oldest first,
// with their stored objects.
func (r *Recordings) Find(ctx context.Context, orgID uuid.UUID, f recordings.Filter) ([]recordings.Recording, error) {
	return findRecordings(ctx, r.pool, orgID, f)
}

// ponytail: Find returns every match in one answer; page it if a hold or a rule ever matches more than memory allows.
func findRecordings(ctx context.Context, pool *pgxpool.Pool, orgID uuid.UUID, f recordings.Filter) ([]recordings.Recording, error) {
	if len(f.SessionIDs) == 0 && len(f.UserIDs) == 0 && len(f.ResourceIDs) == 0 {
		return nil, errEmptyFilter
	}
	var rows []dbq.FindRecordingsRow
	err := dbx.InOrg(ctx, pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		rows, err = dbq.New(tx).FindRecordings(ctx, dbq.FindRecordingsParams{OrgID: orgID, SessionIds: f.SessionIDs,
			UserIds: f.UserIDs, ResourceIds: f.ResourceIDs, After: bound(f.From), Before: bound(f.To)})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]recordings.Recording, len(rows))
	for i, row := range rows {
		if out[i], err = toRecording(row); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// toRecording is the recording of a FindRecordings row with its stored objects.
func toRecording(row dbq.FindRecordingsRow) (recordings.Recording, error) {
	r := recordings.Recording{OrgID: row.OrgID, SessionID: row.SessionID, UserID: row.UserID, ResourceID: row.ResourceID,
		StartedAt: row.StartedAt, EndedAt: row.EndedAt,
		Objects: recordingObjects(row.OrgID, row.SessionID, int(row.Chunks), row.ChunkVersions, row.ManifestVersion)}
	return r, json.Unmarshal(row.Labels, &r.Labels)
}

// bound is t as an optional query bound: zero is open.
func bound(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// recordingObjects lists chunks 0 … chunks-1 at their versions and the
// manifest object when one was written.
func recordingObjects(orgID, sessionID uuid.UUID, chunks int, versions []string, manifest *string) []recordings.Object {
	objects := make([]recordings.Object, 0, chunks+1)
	for seq := range chunks {
		objects = append(objects, recordings.Object{Key: ChunkKey(orgID, sessionID, seq), Version: chunkVersion(versions, seq)})
	}
	if manifest != nil {
		objects = append(objects, recordings.Object{Key: ManifestKey(orgID, sessionID), Version: *manifest})
	}
	return objects
}

// chunkVersion is the stored version of chunk seq; "" for a recording
// started before versions were kept.
func chunkVersion(versions []string, seq int) string {
	if seq < len(versions) {
		return versions[seq]
	}
	return ""
}
