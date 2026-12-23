package kubeproxy

import (
	"cmp"
	"net/http"
	"strings"

	"github.com/werbot/werbot/internal/gateway/httpproxy"
)

const (
	jsonType       = "application/json"
	reasonInternal = "InternalError"
)

// FiltersOutput marks the connector: every answer passes the session's output
// filter, and the output of an exec that of its child session. A copy and a
// port-forward, which no filter reads, are refused by the restrictions of a
// filtered session.
func (*Connector) FiltersOutput() {}

// askJSON is h of a request whose answer the output filter has to read: it accepts
// JSON only, with the parameters of the client, which ask for tables or metadata.
func askJSON(h http.Header) http.Header {
	var ranges []string
	for _, v := range h["Accept"] {
		for r := range strings.SplitSeq(v, ",") {
			if mediaType(r) == jsonType {
				ranges = append(ranges, strings.TrimSpace(r))
			}
		}
	}
	h = h.Clone()
	h.Set("Accept", cmp.Or(strings.Join(ranges, ","), jsonType))
	return h
}

// mediaType is v, a media type or range, in lower case without its parameters.
func mediaType(v string) string {
	mt, _, _ := strings.Cut(v, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

// streamMode is how resp passes the output filter: a watch line by line, a log as
// text, any other JSON or text whole, also the Status that refuses a watch or a
// log. Every other type is refused, as StreamLines does with what is no JSON; an
// image too, for the filter does not look into it.
func streamMode(resp *http.Response) httpproxy.StreamMode {
	mt := mediaType(resp.Header.Get("Content-Type"))
	text, markup := mt == "" || strings.HasPrefix(mt, "text/"), mt == "text/html" || mt == "text/xml"
	if st := streamOf(resp.Request.Context()); st != nil && resp.StatusCode == http.StatusOK && (!st.file || text && !markup) {
		return st.mode // of a file only what StreamText reads: a node names a log by its extension
	}
	if text || strings.Contains(mt, "json") {
		return httpproxy.StreamNone
	}
	return httpproxy.StreamLines
}

// refuseAnswer answers a request whose answer the output filter does not pass on.
func refuseAnswer(w http.ResponseWriter, err error) {
	writeStatus(w, http.StatusBadGateway, reasonInternal, err.Error())
}
