package httpproxy

import (
	"encoding/json"
	"mime"
	"net/url"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/platform/argmask"
)

// MaxLogBody bounds the request body a querylog line keeps.
const MaxLogBody = 64 << 10

const (
	masked      = "[masked]"
	maskedValue = "***"
)

// maskQuery keeps the keys of a raw query and replaces each non-empty
// value with "***"; a part without "=" is masked whole.
func maskQuery(raw string) string {
	if raw == "" {
		return ""
	}
	pairs := strings.Split(raw, "&")
	for i, p := range pairs {
		if k, v, ok := strings.Cut(p, "="); ok && v != "" {
			pairs[i] = k + "=" + maskedValue
		} else if !ok && p != "" { // a bare component is all value
			pairs[i] = maskedValue
		}
	}
	return strings.Join(pairs, "&")
}

// logBody is the request body b as a querylog line keeps it: JSON and form
// bodies with the values of secret-named keys masked, text as it is, all
// with the session's credential values and the fields of paths masked (in a
// text only when it is JSON); "" for any other type, for a JSON or form body
// past MaxLogBody or one that does not parse (it cannot be masked by key; with
// paths such a JSON body is "[masked]"). Text past MaxLogBody is cut.
func logBody(set secretSet, paths []string, contentType string, b []byte) string {
	mt, _, _ := mime.ParseMediaType(contentType)
	switch {
	case isJSON(mt):
		return jsonBody(b, set, paths)
	case mt == "application/x-www-form-urlencoded":
		return formBody(b, set, paths)
	case strings.HasPrefix(mt, "text/"):
		if len(paths) > 0 {
			b = maskText(b, splitPaths(paths), nil)
		}
		text := set.text(string(b))
		if len(text) > MaxLogBody {
			return gateway.TruncateUTF8(text, MaxLogBody) + dbproxy.Truncated
		}
		return text
	}
	return ""
}

// isJSON reports a JSON media type.
func isJSON(mediaType string) bool {
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

func jsonBody(b []byte, set secretSet, paths []string) string {
	if len(b) > MaxLogBody {
		return ""
	}
	var v any
	if json.Unmarshal(MaskJSON(b, paths), &v) != nil {
		return ""
	}
	argmask.Keys(v)
	out, err := json.Marshal(maskStrings(v, set))
	if err != nil {
		return ""
	}
	return string(out)
}

// maskStrings masks the credential values in every string of v.
func maskStrings(v any, set secretSet) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = maskStrings(e, set)
		}
	case []any:
		for i, e := range t {
			t[i] = maskStrings(e, set)
		}
	case string:
		return set.field(t)
	}
	return v
}

func formBody(b []byte, set secretSet, paths []string) string {
	if len(b) > MaxLogBody {
		return ""
	}
	form, err := url.ParseQuery(string(b))
	if err != nil {
		return ""
	}
	fields := splitPaths(paths)
	for k, vs := range form {
		for i := range vs {
			if argmask.SecretKey(k) || fields.match([][]byte{[]byte(k)}) {
				vs[i] = masked
			} else {
				vs[i] = set.field(vs[i])
			}
		}
	}
	return form.Encode()
}
