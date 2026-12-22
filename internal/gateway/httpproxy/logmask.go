package httpproxy

import (
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/mask"
	"github.com/werbot/werbot/internal/platform/argmask"
)

// MaxLogBody bounds the request body a querylog line keeps.
const MaxLogBody = 64 << 10

const (
	masked      = "[masked]"
	maskedValue = "***"
)

// secretSet is the credential values of a session as its querylog and the
// headers of an agent's answers mask them. A value is masked wherever it
// occurs, except a header value of a headers credential shorter than
// mask.MinSecretLen bytes (rarely a secret, and it would hide ordinary text, as
// in Secret.Redact): that is masked only where it is a whole field value, a
// JSON string or a form value.
type secretSet struct {
	long, short []string
	longest     int            // the length of the longest of long
	cookies     []*http.Cookie // of a cookie credential
}

func newSecretSet(cfg Config, cookies []*http.Cookie) (set secretSet) {
	set.cookies = cookies
	for _, v := range cfg.Injection.Secret.Values() {
		switch {
		case len(v) == 0:
		case cfg.Injection.Secret.Kind == "headers" && len(v) < mask.MinSecretLen:
			set.short = append(set.short, string(v))
		default:
			set.long = append(set.long, string(v))
			set.longest = max(set.longest, len(v))
		}
	}
	return set
}

// text is s without the long values.
func (set secretSet) text(s string) string {
	for _, v := range set.long {
		s = strings.ReplaceAll(s, v, masked)
	}
	return s
}

// with is set and the long value v; set itself when v is empty.
func (set *secretSet) with(v string) *secretSet {
	if v == "" {
		return set
	}
	out := *set
	out.long = append([]string{v}, set.long...)
	return &out
}

// headers masks the long values in every value of h, in place, and the values
// of the cookies h sets under the name of an injected one; a nil set, that of a
// person's session, masks nothing.
func (set *secretSet) headers(h http.Header) {
	if set == nil {
		return
	}
	for k, vs := range h {
		for i, v := range vs {
			if k == "Set-Cookie" { // first: text may replace a part of the cookie's name
				v = set.setCookie(v)
			}
			vs[i] = set.text(v)
		}
	}
}

// setCookie is the Set-Cookie line with its value masked when it names a cookie
// of the credential: the application renewed it. A line that cannot be read but
// begins with such a name keeps nothing else.
func (set *secretSet) setCookie(line string) string {
	c, err := http.ParseSetCookie(line)
	for _, own := range set.cookies {
		switch {
		case err != nil && strings.HasPrefix(strings.TrimSpace(line), own.Name):
			return own.Name + "=" + masked
		case err == nil && c.Name == own.Name:
			_, attrs, ok := strings.Cut(line, ";")
			if ok {
				attrs = ";" + attrs
			}
			return own.Name + "=" + masked + attrs
		}
	}
	return line
}

// field is a field value without the credential: masked when it is a short
// value, else with the long ones removed.
func (set secretSet) field(s string) string {
	for _, v := range set.short {
		if s == v {
			return masked
		}
	}
	return set.text(s)
}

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
