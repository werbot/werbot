package fakes3

import (
	"crypto/md5" //nolint:gosec // the ETag of S3
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// add stores a new version of key and returns its id.
func (f *Server) add(key string, body []byte, marker bool) string {
	if f.Unversioned {
		delete(f.objects, key)
		if !marker {
			f.objects[key] = []*Version{{ID: "null", Body: body}}
		}
		return "null"
	}
	f.next++
	v := &Version{ID: strconv.Itoa(f.next), Body: body, Marker: marker}
	f.objects[key] = append(f.objects[key], v)
	return v.ID
}

func (f *Server) put(w http.ResponseWriter, r *http.Request, body []byte) {
	key, q := r.PathValue("key"), r.URL.Query()
	switch {
	case q.Has("retention"):
		f.lockPut(w, f.find(key, q.Get("versionId")), body, func(v *Version, x lockBody) {
			v.Mode, v.Until = x.Mode, x.RetainUntilDate
		})
	case q.Has("legal-hold"):
		f.lockPut(w, f.find(key, q.Get("versionId")), body, func(v *Version, x lockBody) { v.Hold = x.Status == "ON" })
	case badDigest(w, r, body):
	case q.Has("uploadId"):
		f.putPart(w, q.Get("uploadId"), q.Get("partNumber"), body)
	default:
		id := f.add(key, body, false)
		if f.R2 {
			f.next++
			id = fmt.Sprintf("%032x", f.next)
		}
		w.Header().Set("ETag", etag(body))
		w.Header().Set("X-Amz-Version-Id", id)
	}
}

// etag is the entity tag that S3 gives an object of one part.
func etag(body []byte) string { return fmt.Sprintf(`"%x"`, md5.Sum(body)) } //nolint:gosec // the ETag of S3, not a security hash

// lockBody is the XML of a retention or legal hold request.
type lockBody struct {
	Mode            string
	RetainUntilDate time.Time
	Status          string
}

func (f *Server) lockPut(w http.ResponseWriter, v *Version, body []byte, set func(*Version, lockBody)) {
	var x lockBody
	switch {
	case v == nil:
		Error(w, http.StatusNotFound, "NoSuchVersion")
	case xml.Unmarshal(body, &x) != nil:
		Error(w, http.StatusBadRequest, "MalformedXML")
	default:
		set(v, x)
	}
}

func (f *Server) get(w http.ResponseWriter, r *http.Request, _ []byte) {
	q := r.URL.Query()
	id := q.Get("versionId")
	v := f.find(r.PathValue("key"), id)
	switch {
	case v == nil && id != "":
		Error(w, http.StatusNotFound, "NoSuchVersion") // as S3 and SeaweedFS answer a missing version
	case v == nil:
		Error(w, http.StatusNotFound, "NoSuchKey")
	case q.Has("retention"), q.Has("legal-hold"):
		lockGet(w, v, q.Has("retention"))
	default:
		w.Header().Set("ETag", etag(v.Body))
		w.Header().Set("X-Amz-Version-Id", v.ID)
		_, _ = w.Write(v.Body)
	}
}

func lockGet(w http.ResponseWriter, v *Version, retention bool) {
	w.Header().Set("Content-Type", "application/xml")
	switch {
	case !retention && v.Hold:
		_, _ = fmt.Fprint(w, `<LegalHold><Status>ON</Status></LegalHold>`)
	case !retention:
		_, _ = fmt.Fprint(w, `<LegalHold><Status>OFF</Status></LegalHold>`)
	case v.Until.IsZero():
		Error(w, http.StatusNotFound, "NoSuchObjectLockConfiguration")
	default:
		_, _ = fmt.Fprintf(w, `<Retention><Mode>%s</Mode><RetainUntilDate>%s</RetainUntilDate></Retention>`,
			v.Mode, v.Until.UTC().Format(time.RFC3339))
	}
}
