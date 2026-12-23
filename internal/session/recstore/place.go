package recstore

import (
	"net/url"
	"path/filepath"
)

// Place names where the store keeps its objects, for people: the directory.
func (f *FS) Place() string {
	if abs, err := filepath.Abs(f.root); err == nil {
		return abs
	}
	return f.root
}

// Place names where the store keeps its objects, for people: the endpoint, without
// what could be a secret in it, and the bucket.
func (s *S3) Place() string {
	u, err := url.Parse(s.endpoint)
	if err != nil || u.Host == "" { // AWS, or nothing that a request could go to
		return s.bucket
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).JoinPath(s.bucket).String()
}
