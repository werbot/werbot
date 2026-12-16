package oauth

import "strings"

// AudienceAllowed is the one audience rule of workload JWTs (module and
// gateway): it refuses, ignoring case, spaces and a trailing "/", the empty
// audience, the Werbot API and audiences equal to or prefixed by one of the
// server's own URLs.
func AudienceAllowed(audience string, own ...string) bool {
	aud := normalAudience(audience)
	if aud == "" || aud == Audience {
		return false
	}
	for _, u := range own {
		if u = normalAudience(u); u != "" && strings.HasPrefix(aud, u) {
			return false
		}
	}
	return true
}

// normalAudience is a lowercased without spaces and a trailing "/".
func normalAudience(a string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(a), "/"))
}
