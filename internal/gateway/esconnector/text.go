package esconnector

import (
	"net/http"
	"strings"

	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// operation is the Guard's operation of request r with body: the text the
// classifier, the approvers and the querylog read (connes.RequestText of
// the escaped path and the query as the database gets them). It is opaque
// for a body the classifier cannot read (Ruling G14). sealed is true for a
// body masked whole: its path keeps its classes, but its text is not the
// request, so no approval may cover it.
func operation(r *http.Request, body []byte) (op dbproxy.Op, sealed bool) {
	uri := r.URL.EscapedPath()
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		uri += "?" + r.URL.RawQuery
	}
	text, whole := connes.RequestText(r.Method, uri, body)
	unreadable := len(body) > 0 && !connes.ReadableBody(contentType(r), strings.Join(r.Header.Values("Content-Encoding"), ", "))
	return dbproxy.Op{Kind: "request", Text: text, Opaque: unreadable}, unreadable || whole
}

// contentType is the request's one Content-Type; "" (unreadable) for none
// or more than one.
func contentType(r *http.Request) string {
	if v := r.Header.Values("Content-Type"); len(v) == 1 {
		return v[0]
	}
	return ""
}
