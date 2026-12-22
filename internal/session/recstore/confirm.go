package recstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// errKeepsVersions: a deletion by key would leave, or has left, the versions.
var errKeepsVersions = errors.New("the bucket keeps versions but has no version listing")

// asked are the versions of one request that its answer has not named yet.
type asked map[version]bool

// take removes and returns the asked version that an entry of the answer names.
// An entry without a version id names the "null" version, or what was asked by
// key only.
func (a asked) take(key, id string) (version, bool) {
	v := version{key, id}
	switch {
	case a[v]:
	case id == "" && a[version{key, "null"}]:
		v[1] = "null"
	default:
		v[1] = "" // asked by key only
	}
	found := a[v]
	delete(a, v)
	return v, found
}

// deletedVersion is the version a Deleted entry names: SeaweedFS names a
// deleted delete marker by DeleteMarkerVersionId alone.
func deletedVersion(d types.DeletedObject) string {
	if v := aws.ToString(d.VersionId); v != "" || !aws.ToBool(d.DeleteMarker) {
		return v
	}
	return aws.ToString(d.DeleteMarkerVersionId)
}

// keepsVersions reports an entry for an object asked by key that names a version
// or a delete marker: the object is not gone.
func keepsVersions(v version, d types.DeletedObject) bool {
	return v[1] == "" && (aws.ToString(d.VersionId) != "" || aws.ToBool(d.DeleteMarker) || aws.ToString(d.DeleteMarkerVersionId) != "")
}

// confirm compares the answer with what was asked and counts each version once.
// A version the answer does not name ends the call: the answers of the store
// mean nothing. So does an answer of nothing but refusals without a lock; after
// any other refusal the call goes on and ends with it.
func (d *deletion) confirm(ctx context.Context, batch []types.ObjectIdentifier, out *s3.DeleteObjectsOutput) error {
	left := make(asked, len(batch))
	for _, o := range batch {
		left[versionOf(o)] = true
	}
	before := d.deleted + d.locked
	if err := d.confirmed(left, out.Deleted); err != nil {
		return err
	}
	refused, err := d.refusals(ctx, left, out.Errors)
	switch {
	case err != nil:
		return err
	case refused != nil && (len(left) > 0 || d.deleted+d.locked == before):
		return refused
	case len(left) > 0:
		return fmt.Errorf("%d deletions not confirmed", len(left))
	case d.refused == nil:
		d.refused = refused
	}
	return nil
}

// confirmed counts the versions the store names as deleted.
func (d *deletion) confirmed(left asked, entries []types.DeletedObject) error {
	for _, e := range entries {
		v, ok := left.take(aws.ToString(e.Key), deletedVersion(e))
		switch {
		case !ok:
		case keepsVersions(v, e):
			return errKeepsVersions
		default:
			d.deleted++
			d.gone[v] = true
		}
	}
	return nil
}

// refusals notes the versions the store refused to delete: those a lock keeps
// are counted, the first other one is returned as refused. err is the end of ctx.
// ponytail: one or two requests for each locked version, one after the other and
// in every call; read the locks after the last page if thousands of them ever
// fill the front of a prefix and use up the time limit.
func (d *deletion) refusals(ctx context.Context, left asked, refusals []types.Error) (refused, err error) {
	for _, e := range refusals {
		v, ok := left.take(aws.ToString(e.Key), aws.ToString(e.VersionId))
		if ok {
			d.stays[v] = 0
		}
		if ok && d.s.isLocked(ctx, v) { // the version that was refused
			d.locked++
			continue
		}
		if ctx.Err() != nil { // the lock was not read
			return nil, ctx.Err()
		}
		if refused == nil {
			d.s.logRefusal(e)
			refused = fmt.Errorf("delete: %s", plain(aws.ToString(e.Code))) // the listed key is text of the store
		}
	}
	return refused, nil
}

// isLocked reports a retention or a legal hold on the version. A lock that
// cannot be read is none: the refusal stays an error.
func (s *S3) isLocked(ctx context.Context, v version) bool {
	ctx, cancel := context.WithTimeout(ctx, s.requestLimit)
	defer cancel()
	key, id := aws.String(v[0]), versionID(v[1])
	r, err := s.client.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: aws.String(s.bucket), Key: key, VersionId: id})
	if err == nil && r.Retention != nil && aws.ToTime(r.Retention.RetainUntilDate).After(time.Now()) {
		return true
	}
	h, err := s.client.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{Bucket: aws.String(s.bucket), Key: key, VersionId: id})
	return err == nil && h.LegalHold != nil && h.LegalHold.Status == types.ObjectLockLegalHoldStatusOn
}
