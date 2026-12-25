package httpproxy

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

// errUnreadable is a body the output filter would not read as its client does.
var errUnreadable = errors.New("httpproxy: a body the output filter cannot read")

// unfilterable reports an answer that cannot pass the output filter as a whole:
// frames, an event stream, which may have no end, or one in a charset that the
// filter would read as other characters.
func (m *answerMask) unfilterable(mt string, resp *http.Response) bool {
	return m.filter != nil && (mt == "text/event-stream" || frames(mt, resp) ||
		slices.ContainsFunc(resp.Header["Content-Type"], foreignCharset))
}

// foreignCharset reports a content type that declares another charset than UTF-8
// and those that share its ASCII characters, or has a parameter that cannot be
// read: its client may find a charset there.
func foreignCharset(contentType string) bool {
	if contentType == "" {
		return false
	}
	_, params, err := mime.ParseMediaType(contentType)
	cs := strings.ToLower(params["charset"])
	return err != nil || !slices.Contains([]string{"", "utf-8", "utf8", "us-ascii"}, cs) &&
		!strings.HasPrefix(cs, "iso-8859-") && !strings.HasPrefix(cs, "windows-125")
}

// binary passes the binary answer resp on, whose body starts with head. The
// output filter reads only text and JSON, so under it only an image or a font
// passes, unread and without trailers.
func (m *answerMask) binary(resp *http.Response, head []byte) error {
	if m.filter == nil {
		return nil
	}
	if !isImageOrFont(resp.Header["Content-Type"], head) {
		return unmaskable(m.format(resp))
	}
	resp.Body, resp.Trailer = &noTrailers{resp.Body, resp}, nil
	return nil
}

// isImageOrFont reports whether every declared content type, one per header
// line, and the content that starts with head are of an image or a font. A head
// without a NUL byte may be a text: a few letters make one look like a bitmap or
// a font, and the heads of these formats have a NUL in practice.
func isImageOrFont(contentTypes []string, head []byte) bool {
	return bytes.IndexByte(head, 0) >= 0 && isImageOrFontType(http.DetectContentType(head)) &&
		!slices.ContainsFunc(contentTypes, func(ct string) bool { return !isImageOrFontType(ct) })
}

// isImageOrFontType reports a type of binary images or fonts: a drawing in XML, a
// bitmap in C source and the like are texts, whatever their body holds.
func isImageOrFontType(contentType string) bool {
	mt, _, _ := mime.ParseMediaType(contentType)
	if strings.HasSuffix(mt, "xml") || beginsWith([]byte(mt), "image/svg", "image/x-x", "image/x-portable-", "image/vnd.dxf") {
		return false
	}
	return mt == "application/vnd.ms-fontobject" ||
		beginsWith([]byte(mt), "image/", "font/", "application/font-", "application/x-font-")
}

// noTrailers is the body of resp that drops its trailers: they are there once
// the body has ended, and are copied after Close.
type noTrailers struct {
	io.ReadCloser
	resp *http.Response
}

func (b *noTrailers) Close() error {
	err := b.ReadCloser.Close()
	b.resp.Trailer = nil
	return err
}

// filtered is mask followed by the output filter, so the filter never gets what
// mask hides; mask itself without a filter, the filter alone for a session with
// nothing to mask.
func (m *answerMask) filtered(resp *http.Response, jsonLike bool, mask func([]byte) ([]byte, error)) func([]byte) ([]byte, error) {
	if m.filter == nil {
		return mask
	}
	return func(b []byte) ([]byte, error) {
		var err error
		if len(m.paths) > 0 || m.mask != nil {
			if b, err = mask(b); err != nil {
				return nil, err
			}
		}
		if jsonLike {
			b, err = m.filterJSON(b)
		} else {
			b, err = m.filterText(b, isCode(resp.Header["Content-Type"]))
		}
		switch {
		case errors.Is(err, errUnreadable):
			return nil, unmaskable(m.format(resp))
		case err != nil:
			return nil, filterFailure(err)
		case int64(len(b)) > m.limit: // the filter may make it longer
			return nil, overLimit(m.limit)
		}
		return b, nil
	}
}

// filterFailure refuses an answer the output filter failed on with err, whose text
// is the gateway's own.
func filterFailure(err error) error { return refusedAnswer("werbot: " + err.Error()) }

// filterText is the text b through the filter: as JSON when it is JSON, else as
// one cell. Only UTF-8 is text the filter can read. A text that begins like JSON
// but is none the filter can read is errUnreadable when it has an escape, which
// would hide a value in the cell but not from a client that does read it. Code
// (a script or a style) may begin like that and is not read as JSON, except with
// the prefix of guarded JSON, which no code has.
func (m *answerMask) filterText(b []byte, code bool) ([]byte, error) {
	if bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) {
		return nil, errUnreadable
	}
	text := bytes.TrimLeft(bytes.TrimPrefix(b, utf8BOM), " \t\r\n")
	if beginsWith(text, "{", "[") || jsontext.Value(text).IsValid() {
		if out, err := m.filterJSON(b); !errors.Is(err, errUnreadable) {
			return out, err
		}
	}
	if (beginsWith(text, ")]}'") || !code && beginsWith(text, "{", "[", `"`)) && bytes.Contains(text, []byte(`\u`)) {
		return nil, errUnreadable
	}
	return m.filter.Cell("", b)
}

// isCode reports an answer whose content types, one per header line, are all of a
// script or a style: which of them its client goes by is not known.
func isCode(contentTypes []string) bool {
	return len(contentTypes) > 0 && !slices.ContainsFunc(contentTypes, func(ct string) bool {
		mt, _, _ := strings.Cut(strings.ToLower(ct), ";")
		return !strings.Contains(mt, "javascript") && !strings.Contains(mt, "ecmascript") && strings.TrimSpace(mt) != "text/css"
	})
}

func beginsWith(b []byte, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return bytes.HasPrefix(b, []byte(p)) })
}

// filterJSON is every JSON value of b (one, or several as in ndjson) through the
// filter, with what stands between them as it is; a byte order mark is dropped.
// Bad UTF-8 and a name that comes twice in an object are errUnreadable: a filter
// that decodes the value would see only one of them.
func (m *answerMask) filterJSON(b []byte) ([]byte, error) {
	b = bytes.TrimPrefix(b, utf8BOM)
	dec := jsontext.NewDecoder(bytes.NewBuffer(b))
	out, done := make([]byte, 0, len(b)), 0
	for {
		v, err := dec.ReadValue()
		if errors.Is(err, io.EOF) && done > 0 {
			return append(out, b[done:]...), nil
		}
		if err != nil {
			return nil, errUnreadable
		}
		end := int(dec.InputOffset())
		got, err := m.filter.JSON(slices.Clip(v))
		if err != nil {
			return nil, err
		}
		out = append(append(out, b[done:end-len(v)]...), got...)
		done = end
	}
}
