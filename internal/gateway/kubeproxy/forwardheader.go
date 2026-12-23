package kubeproxy

import (
	"net/http"
	"slices"
	"strings"

	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

const (
	headerWSProtocol  = "Sec-Websocket-Protocol"
	tokenProtocol     = "base64url.bearer.authorization.k8s.io." //nolint:gosec // no credential: what the token of a browser follows, which can set no other header
	tunnelledProtocol = spdy.HeaderSpdy31 + "+"                  // the messages of the WebSocket carry SPDY
)

// Headers of the switch that pass, to the cluster and back. A list of what passes,
// because behind the switch nothing is checked: a second identity, a mark of the
// gateway or an extension that packs the frames must not get there.
var (
	forwardRequest = []string{"User-Agent", httpstream.HeaderProtocolVersion, "Sec-Websocket-Key", "Sec-Websocket-Version"}
	forwardAnswer  = []string{httpstream.HeaderProtocolVersion, "Sec-Websocket-Accept", headerWSProtocol}
)

// forwardHeader is the header of the request to the API server.
func (h *Handler) forwardHeader(r *http.Request, protocol string) http.Header {
	out := pick(r.Header, forwardRequest)
	if ps := webSocketProtocols(r.Header); len(ps) > 0 {
		out.Set(headerWSProtocol, strings.Join(ps, ", "))
	}
	out.Set("Connection", "Upgrade")
	out.Set("Upgrade", protocol)
	id := Identity{User: h.acts.User, UID: h.acts.UID, Groups: h.acts.Groups, Session: h.session.ID.String()}
	for k, vs := range id.headers() {
		out[k] = vs
	}
	return out
}

// webSocketProtocols are the protocols h offers, without the token of a browser.
func webSocketProtocols(h http.Header) (out []string) {
	for p := range strings.SplitSeq(strings.Join(h.Values(headerWSProtocol), ","), ",") {
		p = strings.TrimSpace(p)
		if token := len(p) >= len(tokenProtocol) && strings.EqualFold(p[:len(tokenProtocol)], tokenProtocol); p != "" && !token {
			out = append(out, p)
		}
	}
	return out
}

// pick is h with the headers of names alone, which are canonical.
func pick(h http.Header, names []string) http.Header {
	out := http.Header{}
	for _, name := range names {
		if vs := h[name]; len(vs) > 0 {
			out[name] = vs
		}
	}
	return out
}

// offered reports whether the protocol in h, the header of a switch, is one of
// request, or none.
func offered(request, h http.Header) bool {
	for _, name := range []string{headerWSProtocol, httpstream.HeaderProtocolVersion} {
		offers := strings.Split(strings.Join(request.Values(name), ","), ",")
		for _, v := range h.Values(name) {
			if !slices.ContainsFunc(offers, func(o string) bool { return strings.TrimSpace(o) == v }) {
				return false
			}
		}
	}
	return true
}
