package recstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

const (
	// requestLimit bounds one request of DeletePrefix with its retries. It is far
	// below deleteLimit, so a bucket that hangs is a fault (timeout) and does not
	// look like a call that ran out of time while it moved on.
	requestLimit = time.Minute
	// deleteLimit bounds a whole DeletePrefix, whatever its caller allows: one
	// large organization does not hold up the others. A purge gives an
	// organization 5 minutes a run; the last one is left to record the result.
	deleteLimit = 4 * time.Minute
)

// ErrUnfinished is a DeletePrefix that ctx or its time limit ended: what it
// deleted stays deleted, nothing went wrong, and the next call goes on.
var ErrUnfinished = errors.New("ended before it was done, the next call goes on")

// DeletePrefix deletes every version and delete marker under prefix page by
// page: it lists a page, checks every entry, deletes them and lists again until
// only versions are left that a lock keeps. A page that is not a listing or
// names anything else ends the call before a deletion of that page. Only what
// the store confirms counts, and it asks for no governance bypass.
func (s *S3) DeletePrefix(ctx context.Context, prefix string) (deleted, locked int, err error) {
	return s.DeletePages(ctx, prefix, 0)
}

// DeletePages is DeletePrefix with pages of at most maxKeys entries, or of what
// the store gives when that is 0. A page with more ends the call before a
// deletion, and of an own bucket no more is read than such a page can have.
func (s *S3) DeletePages(ctx context.Context, prefix string, maxKeys int32) (deleted, locked int, err error) {
	full, org, err := deletablePrefix(s.prefix, prefix)
	if err != nil {
		return 0, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.deleteLimit)
	defer cancel()
	d := &deletion{s: s, prefix: full, org: org, maxKeys: maxKeys, byKey: s.isR2(), stays: map[version]int{}}
	err = d.run(ctx)
	if over := ctx.Err(); over != nil && errors.Is(err, over) {
		err = fmt.Errorf("%w: %w", ErrUnfinished, err)
		if d.refused != nil {
			err = d.refused // a fault does not hide behind the time
		}
	}
	if err != nil {
		err = fmt.Errorf("recstore: delete prefix %s: %w", full, err)
	}
	return d.deleted, d.locked, err
}

// version is the key and the version id of an entry; the id is "" for an object
// of a store without a version listing.
type version [2]string

func versionOf(o types.ObjectIdentifier) version {
	return version{aws.ToString(o.Key), aws.ToString(o.VersionId)}
}

// deletion is one DeletePrefix. It holds a page and the versions that stay:
// each of those costs a request, so the time limit bounds them.
type deletion struct {
	s      *S3
	prefix string
	org    uuid.UUID

	maxKeys int32 // of a page; 0: what the store gives

	listed bool // a listing was answered: byKey is settled
	byKey  bool // the store has no version listing and keeps no versions

	deleted, locked int
	gone            map[version]bool // confirmed for the last page
	stays           map[version]int  // refused → the last pass that went by it
	pass            int
	refused         error // the first refusal without a lock
}

// run passes over the listing until a pass from the front deletes nothing. A
// pass that never left the front has shown the whole listing in its last page.
func (d *deletion) run(ctx context.Context) error {
	for {
		before := d.deleted
		moved, err := d.goThrough(ctx)
		if err != nil {
			return err
		}
		if !moved || d.deleted == before {
			return d.refused
		}
	}
}

// goThrough deletes page by page from the front to the end of the listing. Every
// step advances: a page with something to delete is asked for again, and must
// then not name what was deleted; a page of versions that stay is left with its
// marker, and none of them may come again. moved reports a used marker.
func (d *deletion) goThrough(ctx context.Context) (moved bool, err error) {
	d.pass++
	var at marker
	for {
		p, err := d.list(ctx, at)
		if err != nil {
			return moved, fmt.Errorf("list: %w", err)
		}
		todo, err := d.todo(p.entries)
		if err == nil && len(todo) > 0 {
			err = d.deletePage(ctx, todo)
		}
		if err != nil {
			return moved, err
		}
		if len(todo) > 0 {
			continue
		}
		if err := d.goBy(p.entries); err != nil || p.next == (marker{}) {
			return moved, err
		}
		at, moved = p.next, true
	}
}

// todo are the entries that are not known to stay. An entry the store confirmed
// as deleted just before was not deleted, whatever the confirmation said.
func (d *deletion) todo(entries []types.ObjectIdentifier) (todo []types.ObjectIdentifier, err error) {
	still := 0
	for _, o := range entries {
		v := versionOf(o)
		if d.gone[v] {
			still++
		}
		if _, stays := d.stays[v]; !stays {
			todo = append(todo, o)
		}
	}
	if still > 0 {
		return nil, fmt.Errorf("%d objects are still there", still)
	}
	return todo, nil
}

// goBy marks the entries as seen in this pass; one seen before means that the
// listing leads in a circle.
func (d *deletion) goBy(entries []types.ObjectIdentifier) error {
	for _, o := range entries {
		v := versionOf(o)
		if d.stays[v] == d.pass {
			return errStuck
		}
		d.stays[v] = d.pass
	}
	return nil
}

func (d *deletion) deletePage(ctx context.Context, entries []types.ObjectIdentifier) error {
	d.gone = map[version]bool{}
	for batch := range slices.Chunk(entries, deleteBatch) {
		out, err := d.send(ctx, batch)
		if err != nil {
			return d.s.codeOnly(err)
		}
		if err := d.confirm(ctx, batch, out); err != nil {
			return err
		}
	}
	return nil
}

func (d *deletion) send(ctx context.Context, batch []types.ObjectIdentifier) (*s3.DeleteObjectsOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, d.s.requestLimit)
	defer cancel()
	return d.s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(d.s.bucket),
		Delete: &types.Delete{Objects: batch, Quiet: aws.Bool(false)},
	})
}
