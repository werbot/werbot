package fakes3

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

func (f *Server) bucketGet(w http.ResponseWriter, r *http.Request, _ []byte) {
	q := r.URL.Query()
	switch {
	case q.Has("versions") && !f.NoVersions:
		f.listVersions(w, q.Get("prefix"), q.Get("key-marker"), q.Get("version-id-marker"))
	case q.Get("list-type") == "2":
		f.listObjects(w, q.Get("prefix"), q.Get("continuation-token"))
	case q.Has("versioning"):
		f.versioning(w)
	case !q.Has("object-lock"):
		Error(w, http.StatusNotImplemented, "NotImplemented")
	case f.LockCode != 0:
		Error(w, f.LockCode, http.StatusText(f.LockCode))
	case f.LockXML == "":
		Error(w, http.StatusNotFound, "ObjectLockConfigurationNotFoundError")
	default:
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprint(w, f.LockXML)
	}
}

func (f *Server) versioning(w http.ResponseWriter) {
	status := "<Status>Enabled</Status>"
	if f.Unversioned {
		status = ""
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">%s</VersioningConfiguration>`, status)
}

type entry struct {
	key string
	v   *Version
}

// entries are the versions under prefix after the markers: by key, the newest
// version first.
func (f *Server) entries(prefix, keyMarker, idMarker string) (out []entry) {
	keys := make([]string, 0, len(f.objects))
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) && key >= keyMarker {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	last, _ := strconv.Atoi(idMarker)
	for _, key := range keys {
		for _, v := range slices.Backward(f.objects[key]) {
			if id, _ := strconv.Atoi(v.ID); key != keyMarker || id < last {
				out = append(out, entry{key, v})
			}
		}
	}
	return out
}

// pageSize is the most entries of one listing page.
func (f *Server) pageSize() int {
	if f.PageSize == 0 {
		return 1000
	}
	return f.PageSize
}

// listObjects lists the keys under prefix whose latest version is not a delete
// marker, after the key token.
func (f *Server) listObjects(w http.ResponseWriter, prefix, token string) {
	var keys []string
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) && key > token && f.find(key, "") != nil {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	n := min(f.pageSize(), len(keys))
	var b strings.Builder
	for _, key := range keys[:n] {
		fmt.Fprintf(&b, `<Contents><Key>%s</Key></Contents>`, key)
	}
	fmt.Fprintf(&b, `<KeyCount>%d</KeyCount><IsTruncated>%t</IsTruncated>`, n, len(keys) > n)
	if len(keys) > n {
		fmt.Fprintf(&b, `<NextContinuationToken>%s</NextContinuationToken>`, keys[n-1])
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<ListBucketResult>%s</ListBucketResult>`, b.String())
}

func (f *Server) listVersions(w http.ResponseWriter, prefix, keyMarker, idMarker string) {
	all := f.entries(prefix, keyMarker, idMarker)
	size := f.pageSize()
	var b strings.Builder
	for _, e := range all[:min(size, len(all))] {
		tag := "Version"
		if e.v.Marker {
			tag = "DeleteMarker"
		}
		fmt.Fprintf(&b, `<%s><Key>%s</Key><VersionId>%s</VersionId></%s>`, tag, e.key, e.v.ID, tag)
	}
	fmt.Fprintf(&b, `<IsTruncated>%t</IsTruncated>`, len(all) > size)
	if len(all) > size {
		last := all[size-1]
		fmt.Fprintf(&b, `<NextKeyMarker>%s</NextKeyMarker><NextVersionIdMarker>%s</NextVersionIdMarker>`, last.key, last.v.ID)
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<ListVersionsResult>%s</ListVersionsResult>`, b.String())
}

// deleteObjects removes exact versions (refused while locked) or puts a delete
// marker on a key without a version, as a versioned bucket does.
func (f *Server) deleteObjects(w http.ResponseWriter, r *http.Request, body []byte) {
	if !r.URL.Query().Has("delete") {
		Error(w, http.StatusNotImplemented, "NotImplemented")
		return
	}
	var req struct {
		Quiet   bool
		Objects []struct {
			Key       string
			VersionID string `xml:"VersionId"`
		} `xml:"Object"`
	}
	if err := xml.Unmarshal(body, &req); err != nil {
		Error(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	f.deletes = append(f.deletes, len(req.Objects))
	var answer strings.Builder
	for _, o := range req.Objects {
		if f.R2 {
			o.VersionID = "" // it deletes the object and names no version
		}
		markerID, ok := f.remove(o.Key, o.VersionID)
		switch {
		case !ok:
			fmt.Fprintf(&answer, `<Error><Key>%s</Key><VersionId>%s</VersionId><Code>AccessDenied</Code><Message>locked</Message></Error>`, o.Key, o.VersionID)
		case !req.Quiet:
			fmt.Fprintf(&answer, `<Deleted>%s</Deleted>`, f.confirmation(o.Key, o.VersionID, markerID))
		}
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = fmt.Fprintf(w, `<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">%s</DeleteResult>`, answer.String())
}

// remove deletes version versionID of key, or, with none, puts a delete marker
// on it. markerID names the marker removed or made; ok is false for a locked
// version. A version that is gone is removed again.
func (f *Server) remove(key, versionID string) (markerID string, ok bool) {
	if versionID == "" {
		if f.objects[key] != nil {
			if id := f.add(key, nil, true); !f.Unversioned {
				markerID = id
			}
		}
		return markerID, true
	}
	v := f.find(key, versionID)
	switch {
	case v == nil:
		return "", true
	case v.locked():
		return "", false
	case v.Marker:
		markerID = versionID
	}
	f.objects[key] = slices.DeleteFunc(f.objects[key], func(x *Version) bool { return x == v })
	return markerID, true
}

// confirmation is the content of a Deleted entry; markerID names the delete
// marker the deletion removed or made.
func (f *Server) confirmation(key, versionID, markerID string) string {
	out := "<Key>" + key + "</Key>"
	short := f.SeaweedFS && (markerID != "" || versionID == "null")
	if versionID != "" && !short {
		out += "<VersionId>" + versionID + "</VersionId>"
	}
	if markerID != "" {
		out += "<DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>" + markerID + "</DeleteMarkerVersionId>"
	}
	return out
}
