package esconnector

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	connes "github.com/werbot/werbot/internal/connector/elasticsearch"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// FiltersOutput marks every reply body as passing the session's output
// filter whole (Ruling C17).
func (Connector) FiltersOutput() {}

// unmaskable is a reply whose format (content type or encoding) the
// session's output filter cannot read.
type unmaskable string

func (u unmaskable) Error() string {
	return "werbot: response format " + string(u) + " cannot be masked"
}

// over is the error of a reply past limit: the failure of the output
// filter (dbproxy.ErrFilterTooLarge) when its buffer is the bound that
// applies (no mask, no smaller agent limit), else limitError.
func (c *session) over(limit int64) error {
	if c.h.Filter != nil && c.h.Mask == nil && (c.h.Limits == nil || c.h.Limits.MaxResultBytes > dbproxy.MaxFilterBuffer) {
		_ = c.h.Filter.Fail()
		return dbproxy.ErrFilterTooLarge
	}
	return limitError(limit)
}

// encoded is the error of a reply in content encoding ce.
func (c *session) encoded(ce string) error {
	if c.h.Filter != nil {
		return unmaskable(ce)
	}
	return errEncoded
}

// filtered is the body b of content type ct through the session's output
// filter: JSON whole, ndjson line by line, text as one cell; an empty body
// as it is. Any other type is unmaskable.
func (c *session) filtered(ct string, b []byte) ([]byte, error) {
	if c.h.Filter == nil || len(b) == 0 {
		return b, nil
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		mt = ct
	}
	switch {
	case mt == "application/x-ndjson" || mt == "application/vnd.elasticsearch+x-ndjson":
		return c.lines(b)
	case mt == "application/json" || strings.HasSuffix(mt, "+json"):
		return c.h.Filter.JSON(b)
	case strings.HasPrefix(mt, "text/") || mt == "application/yaml":
		return c.h.Filter.Cell("", b)
	}
	return nil, unmaskable(mt)
}

// lines passes each non-blank line of an ndjson body through Filter.JSON,
// keeping the line ends.
func (c *session) lines(b []byte) ([]byte, error) {
	out := make([]byte, 0, len(b))
	for line := range bytes.Lines(b) {
		doc := bytes.TrimRight(line, "\r\n")
		end := line[len(doc):]
		if len(bytes.TrimSpace(doc)) > 0 {
			var err error
			if doc, err = c.h.Filter.JSON(doc); err != nil {
				return nil, err
			}
		}
		out = append(append(out, doc...), end...)
	}
	return out, nil
}

// refused turns res into the gateway's 502 naming the format for an
// unmaskable reply, nothing of which reaches the client; any other err is
// returned.
func (x *exchange) refused(res *http.Response, err error) error {
	u, ok := errors.AsType[unmaskable](err)
	if !ok {
		return err
	}
	b, _ := json.Marshal(errorBody{Error: errorDetail{Type: "werbot_exception", Reason: u.Error()}, Status: http.StatusBadGateway})
	_ = res.Body.Close()
	x.status, res.StatusCode, res.Status = http.StatusBadGateway, http.StatusBadGateway, "502 Bad Gateway"
	res.Header = http.Header{}
	res.Header.Set("Content-Type", "application/json")
	res.Header.Set("X-Elastic-Product", "Elasticsearch")
	res.Header.Set(connes.MarkHeader, "1")
	setBody(res, b)
	return nil
}

// setBody makes b the whole body of res.
func setBody(res *http.Response, b []byte) {
	res.Body, res.ContentLength, res.TransferEncoding = io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
	res.Header.Set("Content-Length", strconv.Itoa(len(b)))
}
