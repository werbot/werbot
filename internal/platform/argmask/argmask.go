// Package argmask masks the values of secret-named keys in decoded JSON, so
// the tool call record and the gateway querylog mask the same keys.
package argmask

import "regexp"

// secretKey matches argument names whose values are never recorded.
var secretKey = regexp.MustCompile(`(?i)password|secret|token|key`)

// SecretKey reports whether the value of an argument or form key named k is
// never recorded.
func SecretKey(k string) bool { return secretKey.MatchString(k) }

// Keys replaces in place, at any depth of v, the value of every object key
// that secretKey matches by "[masked]".
func Keys(v any) {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if SecretKey(k) {
				v[k] = "[masked]"
			} else {
				Keys(e)
			}
		}
	case []any:
		for _, e := range v {
			Keys(e)
		}
	}
}
