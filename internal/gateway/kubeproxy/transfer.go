package kubeproxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const errCopyRestricted = "file transfer is restricted for this session"

// noCopy is the channel of the files in a command that copies none.
const noCopy = -1

// copied is the channel that carries the files of a copy as `kubectl cp` runs it:
// chanStdout for one out of the pod, chanStdin for one into it, noCopy for anything
// else. Only the exact argument vectors count: the files of a copy are hashed, any
// other command is recorded.
func (x execRequest) copied() int {
	switch {
	case x.TTY:
	case x.Stdout && !x.Stdin && hashesOut(x.Command):
		return chanStdout
	case x.Stdin && copiesIn(x.Command):
		return chanStdin
	}
	return noCopy
}

var (
	// retriedCopy is the script of `kubectl cp --retries`: a path and the byte to go on
	// from. kubectl quotes the path since 1.34 and writes it as it is before.
	retriedCopy = regexp.MustCompile(`(?s)^tar cf - (.*) \| tail -c\+[0-9]+$`)
	// quotedPath is one path in single quotes. A quote in it is written as
	//
	//	'\''
	quotedPath = regexp.MustCompile(`^'(?:[^'-]|'\\'')(?:[^']|'\\'')*'$`)
)

// retriedPath is what stands for the path in the script of --retries; ok is false for
// any other command.
func retriedPath(args []string) (path string, ok bool) {
	if len(args) != 3 || args[0] != "sh" || args[1] != "-c" {
		return "", false
	}
	m := retriedCopy.FindStringSubmatch(args[2])
	if m == nil {
		return "", false
	}
	return m[1], true
}

// hashesOut reports a copy out of the pod whose files are hashed and not recorded: its
// script has one path, which a shell reads as nothing else, or a command would hide in
// it. Any other copy is recorded.
func hashesOut(args []string) bool {
	if path, ok := retriedPath(args); ok {
		return quotedPath.MatchString(path) || plainWord.MatchString(path) && !isOption(path)
	}
	return copiesOut(args)
}

// copiesOut reports `tar cf - <paths>` or its form with --retries, whatever the path of
// that has in it: a session without file transfer refuses it.
func copiesOut(args []string) bool {
	if _, ok := retriedPath(args); ok {
		return true
	}
	return len(args) > 3 && slices.Equal(args[:3], []string{"tar", "cf", "-"}) && !slices.ContainsFunc(args[3:], isOption)
}

// copiesIn reports `tar [--no-same-permissions --no-same-owner] -xmf - [-C <dir>]`.
func copiesIn(args []string) bool {
	if len(args) > 3 && args[1] == "--no-same-permissions" && args[2] == "--no-same-owner" {
		args = slices.Delete(slices.Clone(args), 1, 3)
	}
	if len(args) == 5 && args[3] == "-C" && args[4] != "" { // whatever follows -C is the directory
		args = args[:3]
	}
	return slices.Equal(args, []string{"tar", "-xmf", "-"})
}

// isOption reports an argument tar would not take for a path.
func isOption(arg string) bool { return arg == "" || strings.HasPrefix(arg, "-") }

// copyTap passes the files of a copy by the recording of its child session, counted
// and hashed. Nothing passes once the child is cut.
type copyTap struct {
	ctx  context.Context // of the child
	mu   sync.Mutex
	sum  hash.Hash
	n    int64
	dir  int // chanStdin, chanStdout or noCopy
	over bool
}

func newCopyTap(ctx context.Context) *copyTap {
	return &copyTap{ctx: ctx, sum: sha256.New(), dir: noCopy}
}

func (t *copyTap) reader(r io.Reader) io.Reader {
	t.dir = chanStdin
	return tapReader{t, r}
}

func (t *copyTap) writer(w io.Writer) io.Writer {
	t.dir = chanStdout
	return tapWriter{t, w}
}

type tapReader struct {
	*copyTap
	r io.Reader
}

func (t tapReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if t.ctx.Err() != nil {
		return 0, context.Cause(t.ctx)
	}
	if !t.add(p[:n]) {
		return 0, io.ErrClosedPipe
	}
	return n, err
}

type tapWriter struct {
	*copyTap
	w io.Writer
}

func (t tapWriter) Write(p []byte) (int, error) {
	if t.ctx.Err() != nil {
		return 0, context.Cause(t.ctx)
	}
	n, err := t.w.Write(p)
	t.add(p[:n])
	return n, err
}

// add counts p, which passed, as activity of the child; false once the line is
// written.
func (t *copyTap) add(p []byte) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.over || len(p) == 0 {
		return !t.over
	}
	t.sum.Write(p)
	t.n += int64(len(p))
	gateway.Touch(t.ctx)
	return true
}

// log writes the size of the copy into e, the line of its command, which ended with
// err, and the hash if that was code 0: any other copy is not whole. Nothing is read any
// more; a write that still waits for the client is not in the size.
func (t *copyTap) log(e *dbproxy.Entry, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.over = true
	switch t.dir {
	case noCopy:
		return
	case chanStdin:
		e.ReqBytes = t.n
	case chanStdout:
		e.RespBytes = t.n
	}
	if err == nil {
		e.SHA256 = hex.EncodeToString(t.sum.Sum(nil))
	} else if exit, exited := errors.AsType[*ExitError](err); exited {
		e.Error = "the copy ended with exit code " + strconv.Itoa(exit.Code)
	}
}
