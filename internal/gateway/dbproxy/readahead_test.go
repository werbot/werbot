package dbproxy

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errSrc = errors.New("database gone")

// readAll reads r in reads of 7 KiB until its error.
func readAll(r io.Reader) ([]byte, error) {
	var out []byte
	p := make([]byte, 7<<10)
	for {
		n, err := r.Read(p)
		out = append(out, p[:n]...)
		if err != nil {
			return out, err
		}
	}
}

func TestReadAheadOrderAndError(t *testing.T) {
	data := make([]byte, 3*ReadAheadBuffers*ReadAheadSize+123)
	for i := range data {
		data[i] = byte(i * 7 / 3) // no period of a buffer's length
	}
	for name, src := range map[string]func() io.Reader{
		"error after the data": func() io.Reader { return io.MultiReader(bytes.NewReader(data), iotest.ErrReader(errSrc)) },
		"error with the data":  func() io.Reader { return iotest.DataErrReader(iotest.HalfReader(bytes.NewReader(data))) },
	} {
		t.Run(name, func(t *testing.T) {
			r := NewReadAhead(src())
			defer r.Close()
			got, err := readAll(r)
			require.True(t, bytes.Equal(data, got), "every byte, in order")
			if name == "error with the data" {
				require.ErrorIs(t, err, io.EOF)
			} else {
				require.ErrorIs(t, err, errSrc)
			}
			_, err2 := r.Read(make([]byte, 1))
			require.Equal(t, err, err2, "the error stays")
		})
	}
}

func TestReadAheadCloseEndsReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, peer := net.Pipe()
		r := NewReadAhead(db)
		read := make(chan error)
		go func() { _, err := r.Read(make([]byte, 1)); read <- err }()
		synctest.Wait()
		require.NoError(t, r.Close())
		require.ErrorIs(t, <-read, net.ErrClosed, "a blocked read ends at Close")
		_ = db.Close() // the owner's close ends the read in progress; the bubble checks no goroutine is left
		_ = peer.Close()
	})
}

// counter is an endless source that counts its reads.
type counter struct{ reads, bytes int }

func (c *counter) Read(p []byte) (int, error) {
	c.reads++
	c.bytes += len(p)
	return len(p), nil
}

func TestReadAheadBoundedAndCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := &counter{}
		r := NewReadAhead(src)
		synctest.Wait() // nobody reads: the goroutine waits for a buffer
		assert.Equal(t, ReadAheadBuffers, src.reads)
		assert.Equal(t, ReadAheadBuffers*ReadAheadSize, src.bytes, "at most the buffers are read ahead")

		_, err := r.Read(make([]byte, ReadAheadSize)) // one buffer back: one more read
		require.NoError(t, err)
		synctest.Wait()
		assert.Equal(t, ReadAheadBuffers, src.reads, "the buffer comes back once the next read needs another")
		_, _ = r.Read(make([]byte, 1))
		synctest.Wait()
		assert.Equal(t, ReadAheadBuffers+1, src.reads)

		require.NoError(t, r.Close()) // the goroutine waiting for a buffer ends; the bubble checks it
		_, err = r.Read(make([]byte, 2*ReadAheadSize))
		require.NoError(t, err, "bytes read before Close are still read")
	})
}
