package fakes3

import (
	"net/http"
	"net/url"
)

// R2Endpoint is an address of Cloudflare R2, in the jurisdiction of the EU.
const R2Endpoint = "https://acc.eu.r2.cloudflarestorage.com"

// R2Client makes f answer as R2 does and is the client for R2Endpoint: its
// requests go to f, none leaves for the named host.
func (f *Server) R2Client() *http.Client {
	f.R2, f.Unversioned = true, true
	return &http.Client{Transport: toFake{f}}
}

type toFake struct{ f *Server }

func (c toFake) RoundTrip(r *http.Request) (*http.Response, error) {
	to, err := url.Parse(c.f.URL)
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = to.Scheme, to.Host
	return http.DefaultTransport.RoundTrip(r)
}

// refusedByR2 answers what R2 does not have, with the codes of the real one for a
// token that may read and write objects, measured 2026-12-30. It gives an object a
// version when it is written, and then knows no request with a version. The answer
// to a retention or a legal hold was not measured: its list of the S3 API has neither.
func (f *Server) refusedByR2(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	switch {
	case !f.R2:
		return false
	case q.Has("versionId"), q.Has("versions"), q.Has("retention"), q.Has("legal-hold"):
		Error(w, http.StatusNotImplemented, "NotImplemented")
	case q.Has("versioning"), q.Has("object-lock"):
		Error(w, http.StatusForbidden, "AccessDenied")
	default:
		return false
	}
	return true
}
