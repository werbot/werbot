package fakes3

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
)

// multipart creates (?uploads) or completes (?uploadId) a multipart upload.
func (f *Server) multipart(w http.ResponseWriter, r *http.Request, body []byte) {
	key, q := r.PathValue("key"), r.URL.Query()
	w.Header().Set("Content-Type", "application/xml")
	switch {
	case q.Has("uploads"):
		f.next++
		id := strconv.Itoa(f.next)
		f.uploads[id] = map[int][]byte{}
		_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, id)
	case q.Has("uploadId"):
		f.complete(w, key, q.Get("uploadId"), body)
	default:
		Error(w, http.StatusNotImplemented, "NotImplemented")
	}
}

func (f *Server) putPart(w http.ResponseWriter, id, number string, body []byte) {
	n, err := strconv.Atoi(number)
	if f.uploads[id] == nil || err != nil {
		Error(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	f.uploads[id][n] = body
	w.Header().Set("ETag", `"`+number+`"`)
}

func (f *Server) complete(w http.ResponseWriter, key, id string, body []byte) {
	var req struct {
		Parts []struct {
			PartNumber int
		} `xml:"Part"`
	}
	parts := f.uploads[id]
	if parts == nil || xml.Unmarshal(body, &req) != nil || len(req.Parts) == 0 {
		Error(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	var object []byte
	for _, p := range req.Parts {
		object = append(object, parts[p.PartNumber]...)
	}
	delete(f.uploads, id)
	w.Header().Set("X-Amz-Version-Id", f.add(key, object, false))
	_, _ = fmt.Fprint(w, `<CompleteMultipartUploadResult></CompleteMultipartUploadResult>`)
}

// deleteObject aborts an upload (?uploadId) or puts a delete marker.
func (f *Server) deleteObject(w http.ResponseWriter, r *http.Request, _ []byte) {
	key, q := r.PathValue("key"), r.URL.Query()
	if q.Has("uploadId") {
		delete(f.uploads, q.Get("uploadId"))
	} else if f.objects[key] != nil {
		f.add(key, nil, true)
	}
	w.WriteHeader(http.StatusNoContent)
}
