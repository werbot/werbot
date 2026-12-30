package orglife

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	// checkWait bounds one step of the check of a bucket.
	checkWait = 5 * time.Second
	// checkKeys is how many entries the check asks of a listing, whose prefix is
	// empty: the answer to a caller who waits needs no page of 1000.
	checkKeys = 10
)

// hostName is a DNS name in lower case without a dot at the end. Its last label
// starts with a letter: resolvers read "1.2.3" and "0x1.2.3.4" as addresses.
var hostName = regexp.MustCompile(`^([a-z0-9_-]+\.)*[a-z][a-z0-9-]*$`)

// The table checks the bucket and the prefix with the same expressions.
var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	prefixPath = regexp.MustCompile(`^[A-Za-z0-9!_.*'()/-]{0,255}/$`)
	regionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	accessKey  = regexp.MustCompile(`^[!-~]{1,128}$`)
)

func invalid(msg string) error { return fmt.Errorf("%s: %w", msg, apperr.ErrInvalidArgument) }

// normalize returns s with its endpoint as scheme and host in lower case and
// the default region, or an error that starts with the name of the wrong field.
func (s StorageSettings) normalize() (StorageSettings, error) {
	var ok bool
	if s.Endpoint, ok = endpoint(s.Endpoint); !ok {
		return s, invalid("endpoint: must be https://host or https://host:port")
	}
	if s.Region == "" {
		s.Region = "us-east-1"
	}
	switch {
	case !bucketName.MatchString(s.Bucket):
		return s, invalid("bucket: must be 3 to 63 of a-z, 0-9, dot and dash, with a letter or digit at both ends")
	case s.Prefix != "" && !validPrefix(s.Prefix):
		return s, invalid("prefix: must be a relative path that ends in a slash, at most 256 characters")
	case !regionName.MatchString(s.Region):
		return s, invalid("region: must be 1 to 64 letters, digits, dashes and underscores")
	case !accessKey.MatchString(s.AccessKey):
		return s, invalid("access_key: must be 1 to 128 printable characters without spaces")
	}
	return s, nil
}

// endpoint is raw as https://host[:port] in lower case, without the default
// port. The address is a part of the place of a recording, so another spelling of
// it is brought to this one or refused: ok is false when the host is not one that
// canonicalHost knows, when the port is empty, starts with 0 or is out of range,
// and when raw has anything else but a slash at its end, such as a user, a path
// or a query.
func endpoint(raw string) (out string, ok bool) {
	raw = strings.TrimSuffix(raw, "/")
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 255 || !strings.EqualFold("https://"+u.Host, raw) || strings.HasSuffix(raw, ":") {
		return "", false
	}
	host, ok := canonicalHost(strings.ToLower(u.Hostname()))
	port := u.Port()
	if port == "" || port == "443" {
		return "https://" + host, ok
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return "https://" + host + ":" + port, ok && err == nil && port[0] != '0'
}

// canonicalHost is the one spelling of a host in lower case, an IPv6 address in
// brackets; ok is false for one that is neither an IP address nor a name of
// hostName, such as an IPv4 address in one number or in hexadecimal numbers.
func canonicalHost(host string) (out string, ok bool) {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host, hostName.MatchString(host)
	}
	if ip = ip.Unmap(); ip.Is4() {
		return ip.String(), true
	}
	return "[" + ip.String() + "]", true
}

func validPrefix(p string) bool {
	return prefixPath.MatchString(p) && !strings.Contains(p, "..") && p != "./" && fs.ValidPath(strings.TrimSuffix(p, "/"))
}

// checkError is a failed check of a bucket. It names the step and the code of
// the failure, never the cause: another party writes that.
type checkError struct{ step, code string }

func (e *checkError) Error() string {
	return "storage check failed: " + e.step + ": " + e.code
}

func (e *checkError) Unwrap() error { return apperr.ErrInvalidArgument }

var errOtherContent = errors.New("the object read is not the one written")

// check writes, reads and deletes an object in the bucket in (checkObject), then
// lists the prefix of the object, which is empty: exports are deleted by listing.
// Nothing of it stays in the bucket. objectLeft: a default retention of the
// bucket refused the deletion and keeps the object.
func (s *Stores) check(ctx context.Context, orgID uuid.UUID, in StorageSettings, secret string) (objectLeft bool, err error) {
	own, err := s.open(ctx, in, secret)
	if err != nil {
		return false, err
	}
	id := uuid.New()
	step, err := s.checkObject(ctx, own.WithPrefix(in.Prefix), orgID, id)
	if errors.Is(err, recstore.ErrRefused) && s.retains(ctx, own) {
		objectLeft, id, err = true, uuid.New(), nil // only an empty prefix asks for both listings
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, &checkError{step, checkCode(err)}
	}
	return objectLeft, s.checkList(ctx, own, in.Prefix+orgID.String()+"/"+id.String()+"/")
}

// checkObject writes, reads and deletes an object in b, each within checkWait, as
// the first chunk of the recording id, which no session has: with the version
// that the bucket gave it, so a key that may not read or delete versions fails
// here and not at the first replay. step names the request of err. An object that
// was written is deleted also when it cannot be read or the caller is gone: once
// the put is sent, a caller who leaves breaks off no request.
func (s *Stores) checkObject(ctx context.Context, b recstore.Bucket, orgID, id uuid.UUID) (step string, err error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	stay := context.WithoutCancel(ctx)
	content, version := []byte("storage check of Werbot "+id.String()), ""
	err = s.within(stay, func(ctx context.Context) (err error) {
		version, err = b.Put(ctx, orgID, id, 0, content)
		return err
	})
	if err != nil {
		return "put", err
	}
	if ctx.Err() == nil {
		err = s.within(stay, func(ctx context.Context) error {
			rc, err := b.Get(ctx, orgID, id, 0, version)
			if err != nil {
				return err
			}
			return holds(rc, content)
		})
	}
	removed := s.within(stay, func(ctx context.Context) error {
		return b.Delete(ctx, orgID, id, []recordings.Object{{Key: b.Key(orgID, id, 0), Version: version}})
	})
	if err != nil {
		return "get", err // the caller learns why the check failed
	}
	return "delete", removed
}

// checkList deletes by listing under prefix, where nothing is: that takes the
// listing of the versions and that of the objects, each with a right of its own.
func (s *Stores) checkList(ctx context.Context, own *recstore.S3, prefix string) error {
	err := s.within(ctx, func(ctx context.Context) error {
		_, _, err := own.DeletePages(ctx, prefix, checkKeys)
		return err
	})
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return &checkError{"list", listCode(err)}
	}
	return nil
}

// retains reports whether the bucket b locks every object that is written to it.
func (s *Stores) retains(ctx context.Context, b *recstore.S3) bool {
	var lock recordings.LockConfig
	err := s.within(ctx, func(ctx context.Context) (err error) {
		lock, err = b.LockConfig(ctx)
		return err
	})
	return err == nil && lock.DefaultMode != ""
}

func (s *Stores) within(ctx context.Context, do func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.checkWait)
	defer cancel()
	return do(ctx)
}

// holds reads and closes rc, whose content must be want.
func holds(rc io.ReadCloser, want []byte) error {
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(io.LimitReader(rc, int64(len(want))+1))
	if err == nil && !bytes.Equal(got, want) {
		return errOtherContent
	}
	return err
}

// listCode is checkCode of a listing, with the permission that a refused one
// needs: the two listings need different ones.
func listCode(err error) string {
	if denied, ok := errors.AsType[interface {
		error
		MissingRight() string
	}](err); ok {
		return checkCode(err) + " (needs " + denied.MissingRight() + ")"
	}
	return checkCode(err)
}

// checkCode is the code of an error of recstore: the S3 code or one word.
func checkCode(err error) string {
	switch e, ok := errors.AsType[interface {
		error
		ErrorCode() string
	}](err); {
	case ok:
		return e.ErrorCode()
	case errors.Is(err, fs.ErrNotExist):
		return "NoSuchKey"
	case errors.Is(err, errOtherContent):
		return "content mismatch"
	}
	return "request failed"
}
