package recstore

import (
	"bytes"
	"encoding/xml"
	"errors"
	"net/http"
)

// errNotS3 is a success that S3 does not give to the request, such as the page of
// a proxy or of a parked domain in front of an own bucket.
var errNotS3 = errors.New("the answer is not one of S3")

// mark is what each success of an operation carries. The SDK does not ask for it:
// it takes any answer with a 2xx status for one, and what it does not find in the
// document for empty.
type mark struct {
	etag bool   // a header ETag
	root string // the root element of the body; "" is no body
}

// marks are those of every request of a store. An operation that is not here has
// the zero mark, so that its answer needs a line here as soon as it has a body.
//
// What a foreign answer still passes for: one without a body for a success of the
// operations with the zero mark, and one with an ETag for an object, whose content
// its reader checks.
var marks = map[string]mark{
	"GetObject":  {etag: true}, // the body is the object
	"PutObject":  {etag: true},
	"UploadPart": {etag: true},

	"DeleteObject":         {},
	"AbortMultipartUpload": {},
	"PutObjectRetention":   {},
	"PutObjectLegalHold":   {},

	"DeleteObjects":              {root: "DeleteResult"},
	"ListObjectVersions":         {root: "ListVersionsResult"},
	"ListObjectsV2":              {root: "ListBucketResult"},
	"GetBucketVersioning":        {root: "VersioningConfiguration"},
	"GetObjectLockConfiguration": {root: "ObjectLockConfiguration"},
	"GetObjectRetention":         {root: "Retention"},
	"GetObjectLegalHold":         {root: "LegalHold"},
	"CreateMultipartUpload":      {root: "InitiateMultipartUploadResult"},
	"CompleteMultipartUpload":    {root: "CompleteMultipartUploadResult"},
}

// on reports whether a success with header and body carries m. An Error document
// passes: S3 can send one with status 200, and the SDK makes its error of it.
func (m mark) on(header http.Header, body []byte) bool {
	if m.etag && header.Get("ETag") == "" {
		return false
	}
	if len(body) == 0 {
		return m.root == ""
	}
	root := rootElement(body)
	return root == "Error" || root != "" && root == m.root
}

// rootElement is the name of the root element of the XML document doc, without
// its namespace, or "" when anything but blanks, comments and declarations stands
// before it.
func rootElement(doc []byte) string {
	d := xml.NewDecoder(bytes.NewReader(doc))
	for {
		token, err := d.RawToken()
		if err != nil {
			return ""
		}
		switch t := token.(type) {
		case xml.StartElement:
			return t.Name.Local
		case xml.CharData:
			if len(bytes.Trim(t, "\ufeff \t\r\n")) > 0 {
				return ""
			}
		}
	}
}
