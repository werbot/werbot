package session

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
)

// Begin opens the recording of a session whose resource type records its kind
// as querylog, or of an SFTP session, so the recording has its format before
// the first chunk; a repeat is a no-op. Other recordings are asciicast, opened
// by IngestChunk. A session outside orgID or without its resource is
// apperr.ErrNotFound.
func (r *Recordings) Begin(ctx context.Context, orgID, sessionID uuid.UUID) error {
	var querylog bool
	err := dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		s, err := newStore(tx).SessionResourceType(ctx, dbq.SessionResourceTypeParams{ID: sessionID, OrgID: orgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("session not found: %w", apperr.ErrNotFound)
		}
		querylog = err == nil && logsQueries(s)
		return err
	})
	if err != nil || !querylog {
		return err
	}
	first := r.begin(ctx, orgID, sessionID, connector.RecordQuerylog) // outside a transaction: it may ask the database for the key
	if first.err != nil {
		return first.err
	}
	return dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) error {
		return newStore(tx).CreateRecording(ctx, first.row)
	})
}

// beginning is what the first chunk or Begin needs to create a recording.
type beginning struct {
	row dbq.CreateRecordingParams
	key chunkKey
	err error // the recording cannot begin; one that exists may still go on with key
}

// begin returns the row of a recording of orgID that begins now: its store and
// its data key, made here when the organization has none. Every row that names a
// key is stored after that key, so one without a key means a lost key.
func (r *Recordings) begin(ctx context.Context, orgID, sessionID uuid.UUID, format string) (b beginning) {
	if b.key = r.key(ctx, orgID, sessionID); errors.Is(b.key.err, orgkey.ErrNoKey) {
		b.key = r.firstKey(ctx, orgID, sessionID)
	}
	if b.key.err != nil {
		b.err = writing.keyFailure(ctx, orgID, b.key.err)
		return b
	}
	store, err := r.stores.Current(ctx, orgID)
	if err != nil {
		b.err = writing.storesFailure(ctx, orgID, err)
		return b
	}
	b.row = dbq.CreateRecordingParams{SessionID: sessionID, OrgID: orgID, Store: store, Format: format, EncKey: &b.key.id}
	return b
}

// firstKey creates the data key of orgID, unless the organization has sealed
// recordings: then its key was lost and may come back from a backup, or another
// recording made it a moment ago.
func (r *Recordings) firstKey(ctx context.Context, orgID, sessionID uuid.UUID) (k chunkKey) {
	var used bool
	k.err = dbx.InOrg(ctx, r.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		used, err = newStore(tx).SealedRecordingExists(ctx, orgID)
		return err
	})
	switch {
	case k.err != nil:
		return k
	case used:
		return r.key(ctx, orgID, sessionID)
	}
	k.aead, k.id, k.err = r.keys.AEAD(ctx, orgID, orgkey.PurposeRecording, sessionID)
	return k
}

// logsQueries reports whether session s is recorded as querylog: its type
// records its kind, as querylog or, for an SFTP session (an exec of
// connector.SFTPCommand on a type with an sftp action), as the gateway logs
// its operations (Ruling G16). A child never is.
func logsQueries(s dbq.SessionResourceTypeRow) bool {
	t, ok := connector.Lookup(s.Type)
	if s.ParentID != nil || !ok || !t.Records(connector.Kind(s.Kind)) {
		return false
	}
	if t.RecordFormat == connector.RecordQuerylog {
		return true
	}
	_, sftp := t.SFTPAction()
	return sftp && s.Kind == string(connector.KindExec) && s.Command != nil && *s.Command == connector.SFTPCommand
}
