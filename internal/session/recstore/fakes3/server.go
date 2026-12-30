// Package fakes3 is an in-memory versioned S3 bucket with Object Lock for
// tests. It listens on loopback only.
package fakes3

import (
	"crypto/md5" //nolint:gosec // checks the Content-MD5 header the store sends
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Bucket is the only bucket of the fake.
const Bucket = "werbot-test"

// Version is one stored version of an object, or a delete marker.
type Version struct {
	ID     string
	Body   []byte
	Marker bool
	Until  time.Time // retention
	Mode   string
	Hold   bool // legal hold
}

func (v *Version) locked() bool { return v.Hold || time.Now().Before(v.Until) }

// Request is one journaled request with all its headers.
type Request struct {
	Line   string // "METHOD /path"
	Query  string
	Header http.Header
	Body   []byte
}

// Server is the fake. Every request is journaled; the cleanup fails the test
// when any request carried the governance bypass header. The exported knobs
// are set before the requests they concern.
type Server struct {
	*httptest.Server
	// Intercept sees every request first, outside the lock of the fake, so it
	// may block or answer an error; true means it answered.
	Intercept func(w http.ResponseWriter, r *http.Request) bool
	LockXML   string // GET ?object-lock answer; "" → ObjectLockConfigurationNotFoundError
	LockCode  int    // non-zero: GET ?object-lock answers this status
	PageSize  int    // versions or objects per listing page; 0 → 1000
	// NoVersions answers the version listing 501, as a store without it does.
	NoVersions bool
	// Unversioned keeps one version "null" of a key.
	Unversioned bool
	// SeaweedFS confirms deletions as SeaweedFS 4.48 does, not as AWS: no
	// version id for "null", a delete marker by DeleteMarkerVersionId only.
	SeaweedFS bool
	// R2 answers as Cloudflare R2 does; R2Client sets it.
	R2 bool

	mu      sync.Mutex
	objects map[string][]*Version // key → versions, oldest first
	uploads map[string]map[int][]byte
	next    int // last version or upload id
	journal []Request
	deletes []int // keys per DeleteObjects request
}

// New starts a fake that stops with the test.
func New(t testing.TB) *Server {
	t.Helper()
	f := &Server{objects: map[string][]*Version{}, uploads: map[string]map[int][]byte{}}
	mux := http.NewServeMux()
	route := func(pattern string, h func(w http.ResponseWriter, r *http.Request, body []byte)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.journal = append(f.journal, Request{r.Method + " " + r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
			f.mu.Unlock()
			if f.Intercept != nil && f.Intercept(w, r) {
				return
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if r.PathValue("bucket") != Bucket {
				Error(w, http.StatusNotFound, "NoSuchBucket")
				return
			}
			if !f.refusedByR2(w, r) {
				h(w, r, body)
			}
		})
	}
	route("PUT /{bucket}/{key...}", f.put)
	route("GET /{bucket}/{key...}", f.get)
	route("POST /{bucket}/{key...}", f.multipart)
	route("DELETE /{bucket}/{key...}", f.deleteObject)
	route("GET /{bucket}", f.bucketGet)
	route("POST /{bucket}", f.deleteObjects)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(func() {
		f.Close()
		for _, r := range f.Requests() {
			if r.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
				t.Errorf("%s?%s carried the governance bypass header", r.Line, r.Query)
			}
		}
	})
	return f
}

// Error writes an S3 error answer.
func Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func badDigest(w http.ResponseWriter, r *http.Request, body []byte) bool {
	md := r.Header.Get("Content-MD5")
	sum := md5.Sum(body) //nolint:gosec // see import
	if md == "" || md == base64.StdEncoding.EncodeToString(sum[:]) {
		return false
	}
	Error(w, http.StatusBadRequest, "BadDigest")
	return true
}

// Find returns version id of key ("" the latest), or nil; a delete marker on
// top hides the latest.
func (f *Server) Find(key, id string) *Version {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.find(key, id)
}

func (f *Server) find(key, id string) *Version {
	vs := f.objects[key]
	if id == "" {
		if len(vs) == 0 || vs[len(vs)-1].Marker {
			return nil
		}
		return vs[len(vs)-1]
	}
	if i := slices.IndexFunc(vs, func(v *Version) bool { return v.ID == id }); i >= 0 {
		return vs[i]
	}
	return nil
}

// Count is the number of versions and delete markers of keys under prefix.
func (f *Server) Count(prefix string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, vs := range f.objects {
		if strings.HasPrefix(key, prefix) {
			n += len(vs)
		}
	}
	return n
}

// Uploads is the number of multipart uploads neither completed nor aborted.
func (f *Server) Uploads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

// Requests are the requests in the order they came.
func (f *Server) Requests() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.journal)
}

// Lines are the "METHOD /path" of the requests.
func (f *Server) Lines() []string {
	var out []string
	for _, r := range f.Requests() {
		out = append(out, r.Line)
	}
	return out
}

// DeleteSizes is the number of keys of each DeleteObjects request.
func (f *Server) DeleteSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deletes)
}

// SawAWSChunked reports a request with the aws-chunked encoding.
func (f *Server) SawAWSChunked() bool {
	return slices.ContainsFunc(f.Requests(), func(r Request) bool {
		return strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked")
	})
}
