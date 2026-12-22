package sitequery

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The keys of a query stay and its values go, in both forms Text writes a
// query in; every other part of the text stays as it is.
func TestHideValues(t *testing.T) {
	const marker = "rt-k2-secret"
	for _, tc := range []struct {
		name string
		r    Request
		want string
	}{
		{"no query", Request{Method: "POST", Path: "/api/admin/a b?c=d"}, "POST /api/admin/a%20b%3Fc=d"},
		{"values", Request{Method: "GET", Path: "/a", RawQuery: "token=" + marker + "&a=x&a=" + marker}, "GET /a?a=***&a=***&token=***"},
		{"encoded value", Request{Method: "GET", Path: "/a", RawQuery: "k%3D1=%26b%3D" + marker}, "GET /a?k%3D1=***"},
		{"a bare part is all value", Request{Method: "GET", Path: "/a", RawQuery: marker + "&b=1"}, "GET /a?b=***&***"},
		{"unreadable query", Request{Method: "GET", Path: "/a", RawQuery: "a=" + marker + "&%zz=" + marker + ";c=" + marker + "&" + marker},
			"GET /a query!a=***&%25zz=***&c=***&***"},
		{"other tokens", Request{Method: "POST", Path: "/a", RawQuery: "k=" + marker, WebSocket: true, BodyField: "type", BodyValue: "rebuild", BodyParsed: true},
			"POST /a?k=*** websocket body:type=rebuild"},
	} {
		got := HideValues(Text(tc.r))
		assert.Equal(t, tc.want, got, tc.name)
		assert.False(t, strings.Contains(got, marker), tc.name)
	}
}
