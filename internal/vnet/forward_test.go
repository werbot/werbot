//go:build linux || darwin

package vnet

import (
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connectcli"
)

// halves is a connection made of two halves without a half-close.
type halves struct {
	io.Reader
	io.Writer
	io.Closer
}

// leftProgram is the local side of a program that has left: in is its input
// that still waits, output for it fails.
func leftProgram(in io.Reader) halves {
	r, w := io.Pipe()
	_ = r.Close()
	return halves{in, w, w}
}

// lateReader gives s after wait, then io.EOF.
type lateReader struct {
	wait time.Duration
	s    *strings.Reader
}

func (r lateReader) Read(p []byte) (int, error) {
	time.Sleep(r.wait)
	return r.s.Read(p)
}

// The channel closes LeaveDrain after the program has left while the target reads nothing.
func TestPipeProgramLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, target := io.Pipe()
		start := time.Now()
		pipe(leftProgram(strings.NewReader("input")), halves{strings.NewReader("output"), target, target})
		require.Equal(t, connectcli.LeaveDrain, time.Since(start))
	})
}

// Input that the channel still takes goes on after the program has left.
func TestPipeInputAfterLeaving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, target := io.Pipe()
		got := make(chan string, 1)
		go func() {
			time.Sleep(connectcli.LeaveDrain - time.Second)
			b, _ := io.ReadAll(in)
			got <- string(b)
		}()
		pipe(leftProgram(strings.NewReader("last words")), halves{strings.NewReader("output"), target, target})
		require.Equal(t, "last words", <-got)
	})
}

// A target that has finished its output still gets input, however late.
func TestPipeLateInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in, target := io.Pipe()
		got := make(chan string, 1)
		go func() { b, _ := io.ReadAll(in); got <- string(b) }()
		r, w := io.Pipe()
		go func() { _, _ = io.Copy(io.Discard, r) }()
		pipe(halves{lateReader{2 * connectcli.LeaveDrain, strings.NewReader("late")}, w, w}, halves{strings.NewReader("bye"), target, target})
		require.Equal(t, "late", <-got)
	})
}
