package recstore

import (
	"net/url"
	"strings"
)

// isR2 reports whether the endpoint is one of Cloudflare R2, that of a
// jurisdiction (<account>.eu.r2…) too. R2 has no Object Lock and no versions.
func (s *S3) isR2() bool {
	u, err := url.Parse(s.endpoint)
	return err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), ".r2.cloudflarestorage.com")
}

// versionID is the VersionId of a request for an object that was stored as version
// v. R2 names a version when it stores an object, and refuses a request with one:
// it keeps the last object of a key only, so the key is enough.
func (s *S3) versionID(v string) *string {
	if s.isR2() {
		return nil
	}
	return versionID(v)
}
