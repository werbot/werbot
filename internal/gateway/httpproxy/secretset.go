package httpproxy

import (
	"net/http"
	"strings"

	"github.com/werbot/werbot/internal/gateway/mask"
)

// secretSet is the credential values of a session as its querylog and the
// headers of an agent's answers mask them; that of a person's answers has the
// cookies only. A value is masked wherever it occurs, except a header value of a
// headers credential shorter than mask.MinSecretLen bytes (rarely a secret, and
// it would hide ordinary text, as in Secret.Redact): that is masked only where it
// is a whole field value, a JSON string or a form value.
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

// cookiesOnly is what the answers of a person's session hide of set: the values
// of its cookies in Set-Cookie; nil without cookies.
func (set *secretSet) cookiesOnly() *secretSet {
	if len(set.cookies) == 0 {
		return nil
	}
	return &secretSet{cookies: set.cookies}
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
// person's session without injected cookies, masks nothing.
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
// of the credential: the application renewed it. A line whose value cannot be
// read keeps nothing but the name, and so does one without a name that can be
// read when it begins with such a name.
func (set *secretSet) setCookie(line string) string {
	c, nameErr := http.ParseSetCookie(line[:strings.Index(line, "=")+1]) // an empty value; an error without a "="
	_, err := http.ParseSetCookie(line)
	for _, own := range set.cookies {
		switch {
		case nameErr != nil && strings.HasPrefix(strings.TrimSpace(line), own.Name),
			nameErr == nil && err != nil && c.Name == own.Name:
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
