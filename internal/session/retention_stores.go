package session

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/session/dbq"
	"github.com/werbot/werbot/sdk/recordings"
)

// deleteBatch is the most objects of a recording that one request deletes from
// an own bucket: S3 takes no more, and each request has a limit of its own.
const deleteBatch = 1000

// orgRecordings is the place of the pass in the recordings of an organization.
type orgRecordings struct {
	id           uuid.UUID
	afterEnded   time.Time
	afterSession uuid.UUID
	unplanned    bool // the plan could not be read

	// leftOut are the stores (recording.store) and data keys (enc_key) that
	// cannot be used now. Their recordings stay as they are until a later pass.
	leftOut []string
	counted int   // how many of leftOut are in the metric
	cause   error // the first reason why a recording of an own bucket or a lost key stays
	warned  bool  // cause was told
}

// leave leaves the recordings of part, a store or a data key, out of the rest of
// the pass, so that they take no place in its pages. It returns the cause when
// the same may work again soon: then the pass fails and is repeated.
func (o *orgRecordings) leave(ctx context.Context, part string, cause error) error {
	o.leftOut = append(o.leftOut, part)
	o.warn(ctx, cause)
	if orgkey.Unavailable(cause) {
		return cause
	}
	return nil
}

// warn says once for a pass that recordings of o stay although they are due, as
// soon as the first cause is seen: the job may end before the last page. When ctx
// ended, that may be the cause; then giveUp tells it, if only the turn ended.
func (o *orgRecordings) warn(ctx context.Context, cause error) {
	if o.cause == nil {
		o.cause = cause
	}
	if o.cause != nil && !o.warned && ctx.Err() == nil {
		o.warned = true
		slog.WarnContext(ctx, "recording retention: recordings that are due stay", "org_id", o.id, "left_out", o.leftOut, "err", o.cause)
	}
}

// open returns the store that the recording of row lies in, or nil when the
// recording has to stay.
//
// A deletion needs no data key, but a sealed recording whose key is missing or
// is another one stays all the same: a lost key can come back from a backup, and
// what cannot be read deletes nothing.
func (p *retentionPass) open(ctx context.Context, o *orgRecordings, row dbq.FindRecordingsRow) (RecordingStore, error) {
	if row.EncVersion != encPlain {
		if _, err := p.key(ctx, o.id, row.SessionID).of(row.EncKey); err != nil {
			return nil, o.leave(ctx, *row.EncKey, err)
		}
	}
	store, err := p.storeOf(ctx, o.id, row.Store, row.EncVersion)
	if err != nil {
		return nil, o.leave(ctx, row.Store, err)
	}
	return store, nil
}

// ownResult is what became of the deletions from the own bucket in one page.
type ownResult struct {
	kind     string
	err      error // the last failure
	failures int   // of whole requests, not of objects that the bucket keeps
	deleted  bool
}

// down reports whether the bucket does not work: two requests failed, for one may
// be a matter of its recording, and nothing was deleted.
func (r *ownResult) down() bool { return r.failures >= 2 && !r.deleted }

// add counts the deletion of a recording from the own bucket kind.
func (r *ownResult) add(kind string, err error) {
	if err == nil {
		r.deleted = true
		return
	}
	r.kind, r.err = kind, err
	if !errors.Is(err, ErrRefused) {
		r.failures++
	}
}

// giveUp leaves an own bucket out that is down, or deleted nothing in a page
// although its requests used up the turn (cut). Else it would use up the pass, for
// the other recordings of the organization too.
func (o *orgRecordings) giveUp(ctx context.Context, r ownResult, cut bool) {
	o.warn(ctx, r.err)
	if r.down() || cut && r.err != nil && !r.deleted {
		o.leftOut = append(o.leftOut, r.kind)
	}
}

// deleteObjects deletes the objects of r, the recording of row, from store, and
// then, by key, what a transaction that rolled back after its upload may have
// left: the next chunk and, without a manifest in row, the manifest. That comes
// last, once the others are gone: in a versioned bucket a deletion by key adds a
// delete marker, also without an object, and a recording that the bucket keeps
// would get one in each pass.
func deleteObjects(ctx context.Context, store RecordingStore, row dbq.FindRecordingsRow, r recordings.Recording) error {
	size := max(len(r.Objects), 1)
	if isOwn(row.Store) {
		size = deleteBatch
	}
	for batch := range slices.Chunk(r.Objects, size) {
		if err := deleteOnce(ctx, store, row.Store, r, batch); err != nil {
			return err
		}
	}
	left := []recordings.Object{{Key: store.Key(r.OrgID, r.SessionID, int(row.Chunks))}}
	if row.ManifestVersion == nil {
		left = append(left, recordings.Object{Key: store.ManifestKey(r.OrgID, r.SessionID)})
	}
	return deleteOnce(ctx, store, row.Store, r, left)
}

func deleteOnce(ctx context.Context, store RecordingStore, kind string, r recordings.Recording, objects []recordings.Object) error {
	ctx, cancel := requestLimit(ctx, kind)
	defer cancel()
	return store.Delete(ctx, r.OrgID, r.SessionID, objects)
}

// isOwn reports whether kind is an own bucket of an organization.
func isOwn(kind string) bool { return strings.HasPrefix(kind, storeOrg) }
