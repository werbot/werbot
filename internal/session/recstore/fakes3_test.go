package recstore_test

import (
	"crypto/md5" //nolint:gosec // checks the Content-MD5 header the store sends
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// version is one stored version of an object.
type version struct {
	id    string
	body  []byte
	until time.Time // retention
	mode  string
	hold  bool // legal hold
}

func (v *version) locked() bool { return v.hold || time.Now().Before(v.until) }

// object is a versioned key; deleted is a delete marker on top.
type object struct {
	versions []*version
	deleted  bool
}

// request is one journaled request with all its headers.
type request struct {
	line   string // "METHOD /path"
	query  string
	header http.Header
	body   []byte
}

// fakeS3 is a versioned S3 bucket with Object Lock subresources. Every request
// is journaled with its headers; the cleanup fails the test when any request
// carried the governance bypass header.
type fakeS3 struct {
	*httptest.Server
	mu       sync.Mutex
	objects  map[string]*object
	next     int // last version id
	journal  []request
	deletes  []int  // keys per DeleteObjects request
	lockXML  string // GET ?object-lock answer; "" → ObjectLockConfigurationNotFoundError
	lockCode int    // non-zero: GET ?object-lock answers this status
}

// fakeBucket is the only bucket of the fake.
const fakeBucket = "werbot-test"

func newFakeS3(t *testing.T) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: map[string]*object{}}
	mux := http.NewServeMux()
	route := func(pattern string, h func(w http.ResponseWriter, r *http.Request, body []byte)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.journal = append(f.journal, request{r.Method + " " + r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
			if r.PathValue("bucket") != fakeBucket {
				s3Error(w, http.StatusNotFound, "NoSuchBucket")
				return
			}
			h(w, r, body)
		})
	}
	route("PUT /{bucket}/{key...}", f.put)
	route("GET /{bucket}/{key...}", f.get)
	route("GET /{bucket}", f.bucketGet)
	route("POST /{bucket}", f.deleteObjects)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.Close()
		for _, r := range f.requests() {
			if r.header.Get("X-Amz-Bypass-Governance-Retention") != "" {
				t.Errorf("%s?%s carried the governance bypass header", r.line, r.query)
			}
		}
	})
	return f
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

// find returns the version id of key ("" the latest), or nil.
func (f *fakeS3) find(key, id string) *version {
	o := f.objects[key]
	if o == nil || len(o.versions) == 0 {
		return nil
	}
	if id == "" {
		if o.deleted {
			return nil
		}
		return o.versions[len(o.versions)-1]
	}
	for _, v := range o.versions {
		if v.id == id {
			return v
		}
	}
	return nil
}

func (f *fakeS3) put(w http.ResponseWriter, r *http.Request, body []byte) {
	key, q := r.PathValue("key"), r.URL.Query()
	switch {
	case q.Has("retention"):
		f.lockPut(w, f.find(key, q.Get("versionId")), body, func(v *version, x lockBody) {
			v.mode, v.until = x.Mode, x.RetainUntilDate
		})
	case q.Has("legal-hold"):
		f.lockPut(w, f.find(key, q.Get("versionId")), body, func(v *version, x lockBody) { v.hold = x.Status == "ON" })
	default:
		if md := r.Header.Get("Content-MD5"); md != "" {
			if sum := md5.Sum(body); md != base64.StdEncoding.EncodeToString(sum[:]) { //nolint:gosec // see import
				s3Error(w, http.StatusBadRequest, "BadDigest")
				return
			}
		}
		o := f.objects[key]
		if o == nil {
			o = &object{}
			f.objects[key] = o
		}
		f.next++
		v := &version{id: strconv.Itoa(f.next), body: body}
		o.versions, o.deleted = append(o.versions, v), false
		w.Header().Set("X-Amz-Version-Id", v.id)
	}
}

// lockBody is the XML of a retention or legal hold request.
type lockBody struct {
	Mode            string
	RetainUntilDate time.Time
	Status          string
}

func (f *fakeS3) lockPut(w http.ResponseWriter, v *version, body []byte, set func(*version, lockBody)) {
	var x lockBody
	switch {
	case v == nil:
		s3Error(w, http.StatusNotFound, "NoSuchVersion")
	case xml.Unmarshal(body, &x) != nil:
		s3Error(w, http.StatusBadRequest, "MalformedXML")
	default:
		set(v, x)
	}
}

func (f *fakeS3) get(w http.ResponseWriter, r *http.Request, _ []byte) {
	id := r.URL.Query().Get("versionId")
	v := f.find(r.PathValue("key"), id)
	switch {
	case v == nil && id != "":
		s3Error(w, http.StatusNotFound, "NoSuchVersion") // as S3 and SeaweedFS answer a missing version
		return
	case v == nil:
		s3Error(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Header().Set("X-Amz-Version-Id", v.id)
	_, _ = w.Write(v.body)
}

func (f *fakeS3) bucketGet(w http.ResponseWriter, r *http.Request, _ []byte) {
	switch {
	case !r.URL.Query().Has("object-lock"):
		s3Error(w, http.StatusNotImplemented, "NotImplemented")
	case f.lockCode != 0:
		s3Error(w, f.lockCode, http.StatusText(f.lockCode))
	case f.lockXML == "":
		s3Error(w, http.StatusNotFound, "ObjectLockConfigurationNotFoundError")
	default:
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprint(w, f.lockXML)
	}
}

// deleteObjects removes exact versions (refused while locked) or puts a delete
// marker on a key without a version, as a versioned bucket does.
func (f *fakeS3) deleteObjects(w http.ResponseWriter, r *http.Request, body []byte) {
	if !r.URL.Query().Has("delete") {
		s3Error(w, http.StatusNotImplemented, "NotImplemented")
		return
	}
	var req struct {
		Objects []struct {
			Key       string
			VersionID string `xml:"VersionId"`
		} `xml:"Object"`
	}
	if err := xml.Unmarshal(body, &req); err != nil {
		s3Error(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	f.deletes = append(f.deletes, len(req.Objects))
	var errs strings.Builder
	for _, o := range req.Objects {
		obj := f.objects[o.Key]
		switch {
		case obj == nil:
		case o.VersionID == "":
			obj.deleted = true
		default:
			if v := f.find(o.Key, o.VersionID); v != nil && v.locked() {
				fmt.Fprintf(&errs, `<Error><Key>%s</Key><VersionId>%s</VersionId><Code>AccessDenied</Code><Message>locked</Message></Error>`, o.Key, o.VersionID)
				continue
			}
			obj.versions = slices.DeleteFunc(obj.versions, func(v *version) bool { return v.id == o.VersionID })
		}
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">%s</DeleteResult>`, errs.String())
}

func (f *fakeS3) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.journal...)
}

func (f *fakeS3) lines() []string {
	var out []string
	for _, r := range f.requests() {
		out = append(out, r.line)
	}
	return out
}

func (f *fakeS3) deleteSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.deletes...)
}

func (f *fakeS3) sawAWSChunked() bool {
	for _, r := range f.requests() {
		if strings.Contains(r.header.Get("Content-Encoding"), "aws-chunked") {
			return true
		}
	}
	return false
}
