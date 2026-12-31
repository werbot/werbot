package httpserver

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closedAfter is a body that the server has closed when all of Reader is read.
type closedAfter struct{ io.Reader }

func (closedAfter) Close() error { return nil }

func (b closedAfter) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = http.ErrBodyReadAfterClose
	}
	return n, err
}

// Only a body that came whole ends well when the server has closed it.
func TestWholeBody(t *testing.T) {
	for _, c := range []struct {
		name   string
		length int64
		want   error
	}{{"whole", 4, nil}, {"cut", 5, http.ErrBodyReadAfterClose}, {"length unknown", -1, http.ErrBodyReadAfterClose}} {
		b, err := io.ReadAll(WholeBody(&http.Request{ContentLength: c.length, Body: closedAfter{strings.NewReader("body")}}))
		require.ErrorIs(t, err, c.want, c.name)
		assert.Equal(t, "body", string(b), c.name)
	}
	assert.Nil(t, WholeBody(&http.Request{}), "no body")
}
