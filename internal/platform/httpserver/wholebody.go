package httpserver

import (
	"errors"
	"io"
	"net/http"
)

// WholeBody is the body of a request that a reverse proxy sends on. The server closes
// the body of an HTTP/1.1 request at the first byte of the answer, and a transport that
// has sent all of it still looks for its end: the error of that read would make it drop
// the connection the answer comes on, and the client would get a cut answer.
func WholeBody(out *http.Request) io.ReadCloser {
	if out.ContentLength <= 0 {
		return out.Body
	}
	return &wholeBody{ReadCloser: out.Body, left: out.ContentLength}
}

type wholeBody struct {
	io.ReadCloser
	left int64
}

func (b *wholeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left == 0 && errors.Is(err, http.ErrBodyReadAfterClose) {
		err = io.EOF
	}
	return n, err
}
