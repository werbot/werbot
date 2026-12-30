package recstore

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

var (
	// errNoVersions: the store does not implement the version listing.
	errNoVersions = errors.New("the store has no version listing")
	// errStuck: a truncated listing that does not lead to a new page.
	errStuck = errors.New("truncated listing that does not advance")
)

// deniedError is a listing that the bucket refused, with the permission that the
// key needs for it.
type deniedError struct {
	error
	right string
}

func (e *deniedError) Unwrap() error { return e.error }

// MissingRight is the permission by the name that AWS gives it.
func (e *deniedError) MissingRight() string { return e.right }

// listFailed is codeOnly(err) of a request that needs right.
func (s *S3) listFailed(err error, right string) error {
	if httpStatus(err) == http.StatusForbidden {
		return &deniedError{s.codeOnly(err), right}
	}
	return s.codeOnly(err)
}

// marker is where a page starts: the key and version markers of a version
// listing, or the continuation token of an object listing. The zero marker is
// the front.
type marker [2]string

// page is one page of a listing; next is the zero marker on the last one.
type page struct {
	entries []types.ObjectIdentifier
	next    marker
}

// list returns the checked page at the marker: versions and delete markers, or
// objects on a store that has no version listing and keeps no versions. A front
// page that names no version counts only when the object listing names nothing too.
func (d *deletion) list(ctx context.Context, at marker) (p page, err error) {
	if !d.byKey {
		p, err = d.versions(ctx, at, !d.listed)
		if errors.Is(err, errNoVersions) {
			err = d.s.keepsNoVersions(ctx)
			d.byKey = err == nil
		}
	}
	if d.byKey {
		p, err = d.objects(ctx, at)
	}
	if err == nil {
		err = d.check(p)
	}
	if err == nil && !d.byKey && len(p.entries) == 0 && at == (marker{}) {
		err = d.noObjects(ctx)
	}
	if err != nil {
		return page{}, err
	}
	d.listed = true
	return p, nil
}

// check refuses a page that is longer than asked for, or names anything but an
// object of the organization under the prefix, or a version listing entry without
// a version: its deletion would leave a delete marker and keep the version.
func (d *deletion) check(p page) error {
	if len(p.entries) == 0 && p.next != (marker{}) {
		return errStuck
	}
	if d.maxKeys > 0 && len(p.entries) > int(d.maxKeys) {
		return errors.New("the listing is longer than asked for")
	}
	for _, o := range p.entries {
		if err := d.checkEntry(versionOf(o)); err != nil {
			return err
		}
	}
	return nil
}

func (d *deletion) checkEntry(v version) error {
	if !strings.HasPrefix(v[0], d.prefix) {
		return errors.New("the listing names a key outside the prefix")
	}
	if org, _, ok := ParseKey(v[0]); ok && org != d.org {
		return errors.New("the listing names a recording of another organization")
	}
	if !d.byKey && v[1] == "" {
		return errors.New("the listing names an object without a version")
	}
	return nil
}

func (d *deletion) noObjects(ctx context.Context) error {
	p, err := d.objects(ctx, marker{})
	if err == nil && (len(p.entries) > 0 || p.next != (marker{})) {
		err = errors.New("the version listing is empty, the object listing is not")
	}
	return err
}

// pageKeys is MaxKeys of a listing.
func (d *deletion) pageKeys() *int32 {
	if d.maxKeys == 0 {
		return nil
	}
	return &d.maxKeys
}

// versions lists one page of the versions and delete markers under the prefix. An
// answer that does not say whether it is truncated is not a listing. errNoVersions
// answers the first request only: a store that has served a page has the listing.
func (d *deletion) versions(ctx context.Context, at marker, first bool) (p page, err error) {
	ctx, cancel := context.WithTimeout(ctx, d.s.requestLimit)
	defer cancel()
	out, err := d.s.client.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{
		Bucket: aws.String(d.s.bucket), Prefix: aws.String(d.prefix), MaxKeys: d.pageKeys(),
		KeyMarker: versionID(at[0]), VersionIdMarker: versionID(at[1]),
	})
	switch {
	case first && notImplemented(err):
		return page{}, errNoVersions
	case err != nil:
		return page{}, d.s.listFailed(err, "s3:ListBucketVersions")
	case out.IsTruncated == nil:
		return page{}, errors.New("the answer is not a version listing")
	}
	for _, v := range out.Versions {
		p.entries = append(p.entries, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
	}
	for _, m := range out.DeleteMarkers {
		p.entries = append(p.entries, types.ObjectIdentifier{Key: m.Key, VersionId: m.VersionId})
	}
	p.next, err = next(*out.IsTruncated, out.NextKeyMarker, out.NextVersionIdMarker)
	return p, err
}

// objects lists one page of the objects under the prefix. An answer without a key
// count is not a listing.
func (d *deletion) objects(ctx context.Context, at marker) (p page, err error) {
	ctx, cancel := context.WithTimeout(ctx, d.s.requestLimit)
	defer cancel()
	out, err := d.s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(d.s.bucket), Prefix: aws.String(d.prefix), MaxKeys: d.pageKeys(), ContinuationToken: versionID(at[0]),
	})
	switch {
	case err != nil:
		return page{}, d.s.listFailed(err, "s3:ListBucket")
	case out.KeyCount == nil:
		return page{}, errors.New("the answer is not an object listing")
	}
	for _, o := range out.Contents {
		p.entries = append(p.entries, types.ObjectIdentifier{Key: o.Key})
	}
	p.next, err = next(aws.ToBool(out.IsTruncated), out.NextContinuationToken, nil)
	return p, err
}

// next is the marker after a page, the zero marker after the last one.
func next(truncated bool, key, version *string) (marker, error) {
	switch {
	case !truncated:
		return marker{}, nil
	case aws.ToString(key) == "":
		return marker{}, errStuck
	}
	return marker{aws.ToString(key), aws.ToString(version)}, nil
}

// keepsNoVersions is nil when a deletion by key deletes the object: the bucket
// never had versions, or the store does not know them. On any other bucket it
// would add a delete marker, and nothing would show what stays behind it.
func (s *S3) keepsNoVersions(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.requestLimit)
	defer cancel()
	var answer *versioningAnswer
	out, err := s.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(s.bucket)}, func(o *s3.Options) {
		answer = &versioningAnswer{HTTPClient: o.HTTPClient}
		o.HTTPClient = answer
	})
	switch {
	case notImplemented(err):
		return nil
	case err != nil:
		return fmt.Errorf("versioning of the bucket: %w", s.listFailed(err, "s3:GetBucketVersioning"))
	case answer.foreign:
		return errors.New("the answer is not a versioning configuration")
	case out.Status != "":
		return errKeepsVersions
	}
	return nil
}

// versioningAnswer notes an answer that is not a versioning configuration: the
// SDK reads any XML, and an empty answer, as a bucket without versions.
type versioningAnswer struct {
	s3.HTTPClient
	foreign bool
}

func (c *versioningAnswer) Do(r *http.Request) (*http.Response, error) {
	res, err := c.HTTPClient.Do(r)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	var root struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
	}
	c.foreign = xml.Unmarshal(body, &root) != nil
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}
