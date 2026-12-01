package recstore_test

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeS3 struct {
	*httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	log     []string
	encs    []string
	deletes []int // keys per DeleteObjects request
}

func newFakeS3(t *testing.T, bucket string) *fakeS3 {
	t.Helper()
	f := &fakeS3{objects: map[string][]byte{}}
	mux := http.NewServeMux()
	noBucket := func(w http.ResponseWriter, r *http.Request) bool {
		if r.PathValue("bucket") == bucket {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist.</Message></Error>`)
		return true
	}
	mux.HandleFunc("PUT /{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		if noBucket(w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.objects[r.PathValue("bucket")+"/"+r.PathValue("key")] = body
		f.record(r)
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /{bucket}/{key...}", func(w http.ResponseWriter, r *http.Request) {
		if noBucket(w, r) {
			return
		}
		f.mu.Lock()
		body, ok := f.objects[r.PathValue("bucket")+"/"+r.PathValue("key")]
		f.record(r)
		f.mu.Unlock()
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			return
		}
		_, _ = w.Write(body)
	})
	mux.HandleFunc("POST /{bucket}", func(w http.ResponseWriter, r *http.Request) {
		if noBucket(w, r) {
			return
		}
		if !r.URL.Query().Has("delete") {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		var req struct {
			Objects []struct{ Key string } `xml:"Object"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		for _, o := range req.Objects {
			delete(f.objects, r.PathValue("bucket")+"/"+o.Key)
		}
		f.deletes = append(f.deletes, len(req.Objects))
		f.record(r)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprint(w, `<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`)
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// record must be called with f.mu held.
func (f *fakeS3) record(r *http.Request) {
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	f.encs = append(f.encs, r.Header.Get("Content-Encoding"))
}

func (f *fakeS3) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *fakeS3) deleteSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.deletes...)
}

func (f *fakeS3) sawAWSChunked() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.encs {
		if strings.Contains(e, "aws-chunked") {
			return true
		}
	}
	return false
}
