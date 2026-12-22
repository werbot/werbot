package httpproxy

import (
	"bufio"
	"bytes"
	"io"
	"mime"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/gateway"
)

// sniffLen is what http.DetectContentType looks at.
const sniffLen = 512

// answerMask masks the answers of an agent's session: the fields the preset
// names (paths) and what the session's output masking hides (mask). Then it
// passes them through the session's output filter, a person's too. It is nil
// for a session with nothing to mask and no filter, whose answers stream.
type answerMask struct {
	paths  maskPaths
	mask   func([]byte) []byte
	filter *gateway.Filter // nil: no filter applies
	limit  int64           // the agent's, of an answer that is masked or filtered, in bytes
	buffer *answerBuffer   // of the session
	hidden *secretSet      // of the request, set by of
	held   *int64          // the bytes of buffer the request has, set by of
}

func newAnswerMask(paths []string, h gateway.SessionHooks) *answerMask {
	if h.Filter == nil && (h.Limits == nil || len(paths) == 0 && h.Mask == nil) {
		return nil
	}
	m := &answerMask{filter: h.Filter, limit: noLimit, buffer: new(answerBuffer)}
	if h.Limits != nil {
		m.paths, m.mask, m.limit = splitPaths(paths), h.Mask, h.Limits.MaxResultBytes
	}
	return m
}

// of is m for the answer to in: its assertion is masked in a body wherever the
// session's credential is.
func (m *answerMask) of(in *inbound) *answerMask {
	if m == nil {
		return nil
	}
	if in.hidden == nil { // a person's under the output filter: a refusal has nothing to hide
		in.hidden = new(secretSet)
	}
	out := *m
	out.hidden, out.held = in.hidden, &in.held
	if a := []byte(in.assertion); m.mask != nil && len(a) > 0 {
		out.mask = func(b []byte) []byte {
			if bytes.Contains(b, a) {
				b = bytes.ReplaceAll(b, a, []byte(masked))
			}
			return m.mask(b)
		}
	}
	return &out
}

// request asks the upstream for an answer that can be masked: whole and
// without a content encoding.
func (m *answerMask) request(pr *httputil.ProxyRequest) {
	if m == nil {
		return
	}
	pr.Out.Header.Set("Accept-Encoding", "identity")
	pr.Out.Header.Del("Range")
	pr.Out.Header.Del("If-Range")
}

// apply masks and filters the body of resp, whatever its status. A body no
// secret can be found in (binary content) passes as it comes, but not under the
// output filter; one that would have to be masked or filtered and cannot be is a
// refusedAnswer, and nothing of it is passed on.
func (m *answerMask) apply(resp *http.Response) error {
	if m == nil {
		return nil
	}
	if bodyless(resp) { // over HTTP/2 the transport hands on what the application sends all the same
		_ = resp.Body.Close()
		resp.Body, resp.Trailer = http.NoBody, nil
		return nil
	}
	mt, err := m.mediaType(resp)
	if err != nil {
		return err
	}
	switch jsonLike := strings.Contains(mt, "json"); {
	case frames(mt, resp):
		return nil
	case !jsonLike && isBinary(mt, resp):
		return m.binary(resp)
	case jsonLike:
		return m.replace(resp, m.filtered(resp, true, m.json))
	}
	return m.replace(resp, m.filtered(resp, false, func(b []byte) ([]byte, error) {
		if bytes.IndexByte(b, 0) >= 0 { // UTF-16 or no text at all: a secret would not be found
			return nil, unmaskable(m.format(resp))
		}
		return maskText(b, m.paths, m.mask), nil
	}))
}

// bodyless reports an answer that has no body, whatever its headers say. An
// upgrade has one, its frames, whatever the method of the request.
func bodyless(resp *http.Response) bool {
	return resp.StatusCode != http.StatusSwitchingProtocols && (resp.Body == http.NoBody || resp.Request.Method == http.MethodHead ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified)
}

// frames reports an answer that is a sequence of protocol frames.
func frames(mt string, resp *http.Response) bool {
	return resp.StatusCode == http.StatusSwitchingProtocols || isGRPC(mt)
}

// mediaType is the media type of resp, "" when it names none. An answer that
// cannot be masked by its form is a refusedAnswer: encoded, a part of a body,
// of several parts, of a type that cannot be read, in frames when the preset
// names fields, or one the output filter cannot read.
func (m *answerMask) mediaType(resp *http.Response) (string, error) {
	if ce := encoding(resp.Header); ce != "" {
		return "", unmaskable(ce)
	}
	ct := resp.Header.Get("Content-Type")
	mt, _, _ := mime.ParseMediaType(ct) // a bad parameter leaves the type
	switch {
	case mt == "" && ct != "":
		return "", unmaskable("")
	case resp.StatusCode == http.StatusPartialContent:
		return "", unmaskable("partial content")
	case strings.HasPrefix(mt, "multipart/"), len(m.paths) > 0 && frames(mt, resp), m.unfilterable(mt, resp):
		return "", unmaskable(m.format(resp))
	}
	return mt, nil
}

// encoding is the first content encoding of h that is one, "" for none.
func encoding(h http.Header) string {
	for _, ce := range h["Content-Encoding"] {
		if ce != "" && !strings.EqualFold(ce, "identity") {
			return ce
		}
	}
	return ""
}

// format is the name a refusal gives the form of resp: its media type without
// the credential, which is masked in the header as sent, before the letter case
// changes and the parameters are cut.
func (m *answerMask) format(resp *http.Response) string {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return "websocket"
	}
	mt, _, _ := strings.Cut(m.hidden.text(resp.Header.Get("Content-Type")), ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

// isBinary reports whether the body of resp, of a type that is neither text nor
// JSON, does not start as text either. A text under such a type is masked.
func isBinary(mt string, resp *http.Response) bool {
	if mt == "" || strings.HasPrefix(mt, "text/") {
		return false
	}
	br := bufio.NewReaderSize(resp.Body, sniffLen)
	head, _ := br.Peek(sniffLen) // a read error comes again with the body
	resp.Body = struct {
		io.Reader
		io.Closer
	}{br, resp.Body}
	return !strings.HasPrefix(http.DetectContentType(head), "text/")
}

// json masks the JSON b; one that cannot be read is Masked as a whole.
func (m *answerMask) json(b []byte) ([]byte, error) {
	out, err := rewriteJSON(b, m.paths, m.mask)
	if err != nil {
		return []byte(Masked), nil
	}
	return out, nil
}

// replace makes f of the whole body the body of resp, without trailers.
func (m *answerMask) replace(resp *http.Response, f func([]byte) ([]byte, error)) error {
	b, err := m.read(resp)
	if err != nil {
		return err
	}
	if len(b) > 0 {
		if b, err = f(b); err != nil {
			return err
		}
	}
	if err = m.hold(int64(len(b))); err != nil { // it may have become longer
		return err
	}
	_ = resp.Body.Close()
	resp.Body, resp.ContentLength, resp.TransferEncoding, resp.Trailer = io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil, nil
	resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
	return nil
}

// agentWriter is the client of an agent's request. It masks the credential in
// the headers of 1xx answers, which ReverseProxy passes on without
// modifyResponse.
type agentWriter struct {
	http.ResponseWriter
	secrets *secretSet
}

func (w agentWriter) WriteHeader(code int) {
	if code < http.StatusOK {
		w.secrets.headers(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap leaves flushing and hijacking to http.ResponseController.
func (w agentWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
