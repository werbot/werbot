package session

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk/recordings"
)

var errEmptyFilter = errors.New("recordings: empty filter")

// storeOf is Stores.For with the limit of a request to an own bucket.
func (c chunkAccess) storeOf(ctx context.Context, orgID uuid.UUID, kind string, encVersion int16) (RecordingStore, error) {
	ctx, cancel := requestLimit(ctx, kind)
	defer cancel()
	return c.stores.For(ctx, orgID, kind, encVersion)
}

// Find returns the finished recordings of orgID that match f, oldest first,
// with their stored objects. A recording whose own bucket is removed or cannot
// be opened is among them, so that a hold keeps it, but its objects have the
// names without the prefix of the bucket: a lock of them fails (ModuleStore)
// until the bucket is back. One warning names the organization.
//
// ponytail: Find returns every match in one answer; page it if a hold or a rule ever matches more than memory allows.
func (r *Recordings) Find(ctx context.Context, orgID uuid.UUID, f recordings.Filter) ([]recordings.Recording, error) {
	rows, err := findRecordings(ctx, r.pool, orgID, f)
	if err != nil {
		return nil, err
	}
	type place struct {
		kind       string
		encVersion int16
	}
	places, warned := map[place]objectKeys{}, false
	out := make([]recordings.Recording, len(rows))
	for i, row := range rows {
		at := place{row.Store, row.EncVersion}
		if places[at] == nil {
			store, err := r.storeOf(ctx, orgID, row.Store, row.EncVersion)
			switch {
			case err == nil:
				places[at] = store
			case orgkey.Unavailable(err): // the same call may work later
				return nil, err
			default:
				places[at] = bareKeys{}
				if !warned {
					slog.WarnContext(ctx, "recordings: a store of the organization cannot be used", "org_id", orgID, "store", row.Store, "err", err)
				}
				warned = true
			}
		}
		if out[i], err = toRecording(row, places[at]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// objectKeys names the objects of a recording; a RecordingStore does.
type objectKeys interface {
	Key(orgID, sessionID uuid.UUID, seq int) string
	ManifestKey(orgID, sessionID uuid.UUID) string
}

// bareKeys are the names without the prefix of a store.
type bareKeys struct{}

func (bareKeys) Key(orgID, sessionID uuid.UUID, seq int) string {
	return ChunkKey(orgID, sessionID, seq)
}
func (bareKeys) ManifestKey(orgID, sessionID uuid.UUID) string { return ManifestKey(orgID, sessionID) }

// findRecordings reads the finished recordings of orgID that match f.
func findRecordings(ctx context.Context, pool *pgxpool.Pool, orgID uuid.UUID, f recordings.Filter) (rows []dbq.FindRecordingsRow, err error) {
	if len(f.SessionIDs) == 0 && len(f.UserIDs) == 0 && len(f.ResourceIDs) == 0 {
		return nil, errEmptyFilter
	}
	err = dbx.InOrg(ctx, pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		rows, err = dbq.New(tx).FindRecordings(ctx, dbq.FindRecordingsParams{OrgID: orgID, SessionIds: f.SessionIDs,
			UserIds: f.UserIDs, ResourceIds: f.ResourceIDs, After: bound(f.From), Before: bound(f.To)})
		return err
	})
	return rows, err
}

// toRecording is the recording of a FindRecordings row with its objects as keys
// names them.
func toRecording(row dbq.FindRecordingsRow, keys objectKeys) (recordings.Recording, error) {
	r := recordings.Recording{OrgID: row.OrgID, SessionID: row.SessionID, UserID: row.UserID, ResourceID: row.ResourceID,
		StartedAt: row.StartedAt, EndedAt: row.EndedAt,
		Objects: recordingObjects(row, keys)}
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
func recordingObjects(row dbq.FindRecordingsRow, keys objectKeys) []recordings.Object {
	objects := make([]recordings.Object, 0, row.Chunks+1)
	for seq := range int(row.Chunks) {
		objects = append(objects, recordings.Object{Key: keys.Key(row.OrgID, row.SessionID, seq), Version: chunkVersion(row.ChunkVersions, seq)})
	}
	if row.ManifestVersion != nil {
		objects = append(objects, recordings.Object{Key: keys.ManifestKey(row.OrgID, row.SessionID), Version: *row.ManifestVersion})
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
