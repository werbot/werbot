package kubeproxy_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// The argument vectors of `kubectl cp` (preflight, Ruling C24).
var (
	copyOut      = []string{"tar", "cf", "-", "/var/log"}
	copyRetry    = []string{"sh", "-c", "tar cf - '/var/log' | tail -c+0"}
	copyRetryOld = []string{"sh", "-c", "tar cf - /var/log | tail -c+0"} // of kubectl 1.30 to 1.33
	copyIn       = []string{"tar", "-xmf", "-", "-C", "/tmp"}
)

const (
	noCopy  = -1
	intoPod = 0
	fromPod = 1
)

// Only the exact argument vectors of `kubectl cp` are a copy; whatever else runs tar
// is recorded.
func TestFileTransferShapeStrict(t *testing.T) {
	for _, c := range []struct {
		want int
		args []string
	}{
		{fromPod, copyOut},
		{fromPod, []string{"tar", "cf", "-", "a b", "c"}},
		{fromPod, copyRetry},
		{fromPod, copyRetryOld},
		{fromPod, []string{"sh", "-c", `tar cf - '/it'\''s here' | tail -c+1048576`}},
		{intoPod, copyIn},
		{intoPod, []string{"tar", "-xmf", "-"}},
		{intoPod, []string{"tar", "--no-same-permissions", "--no-same-owner", "-xmf", "-"}},
		{intoPod, []string{"tar", "--no-same-permissions", "--no-same-owner", "-xmf", "-", "-C", "/tmp"}},
		{intoPod, []string{"tar", "-xmf", "-", "-C", "-d"}},

		{noCopy, nil},
		{noCopy, []string{"tar"}},
		{noCopy, []string{"tar", "cf", "-"}},
		{noCopy, []string{"tar", "cf", "-", ""}},
		{noCopy, []string{"tar", "cf", "-", "-v"}},
		{noCopy, []string{"tar", "cf", "-", "/var", "--verbose"}},
		{noCopy, []string{"tar", "cf", "out.tar", "/var"}},
		{noCopy, []string{"tar", "czf", "-", "/var"}},
		{noCopy, []string{"tar cf - /var"}},
		{noCopy, []string{"tar cf", "-", "/var"}},
		{noCopy, []string{"/bin/tar", "cf", "-", "/var"}},
		{noCopy, []string{"tar", "-xmf", "-", "-C"}},
		{noCopy, []string{"tar", "-xmf", "-", "-C", ""}},
		{noCopy, []string{"tar", "-xmf", "-", "-v", "/tmp"}},
		{noCopy, []string{"tar", "-xmf", "-", "-C", "/tmp", "x"}},
		{noCopy, []string{"tar", "--no-same-owner", "--no-same-permissions", "-xmf", "-"}},
		{noCopy, []string{"tar", "--no-same-permissions", "-xmf", "-"}},
		{noCopy, []string{"tar", "xmf", "-"}},
		{noCopy, []string{"bash", "-c", "tar cf - '/var' | tail -c+0"}},
		{noCopy, []string{"sh", "-c", "tar cf - '/var' | tail -c+0", "x"}},
		{noCopy, []string{"sh", "-c", "tar cf - '/var' | tail -c+0; id"}},
		{noCopy, []string{"sh", "-c", "tar cf - '/var' | tail -c+0\nid"}},
		{noCopy, []string{"sh", "-c", "tar cf - '/var' x | tail -c+0"}},
		{noCopy, []string{"sh", "-c", "tar cf - '/var' '/tmp' | tail -c+0"}},
		{noCopy, []string{"sh", "-c", "tar cf - '-v' | tail -c+0"}},
		{noCopy, []string{"sh", "-c", "tar cf - '' | tail -c+0"}},
		{noCopy, []string{"sh", "-c", "tar cf - '/var' | tail -c+"}},
		{noCopy, []string{"sh", "-c", "tar cf - '/var' | tail -c+0 "}},
	} {
		out := url.Values{"command": c.args, "stdout": {"1"}}
		q := url.Values{"command": c.args, "stdin": {"1"}, "stdout": {"1"}}
		if c.want == noCopy {
			require.Equal(t, noCopy, kubeproxy.CopyOf("exec", out), "%q", c.args)
			require.Equal(t, noCopy, kubeproxy.CopyOf("exec", q), "%q", c.args)
			continue
		}
		if c.want == fromPod {
			require.Equal(t, noCopy, kubeproxy.CopyOf("exec", q), "%q with an input", c.args)
			q = out
		}
		require.Equal(t, c.want, kubeproxy.CopyOf("exec", q), "%q", c.args)
		require.Equal(t, noCopy, kubeproxy.CopyOf("attach", q), "an attach copies nothing")
		q.Set("tty", "1")
		require.Equal(t, noCopy, kubeproxy.CopyOf("exec", q), "nor does a command with a terminal")
		require.Equal(t, noCopy, kubeproxy.CopyOf("exec", url.Values{"command": c.args, "stderr": {"1"}}), "nor one without the stream")
	}
}

const copySize = 1 << 20

func files() []byte { return bytes.Repeat([]byte("0123456789abcdef"), copySize/16) }

func sumOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// tarPod sends files() for a copy out of it, reads a copy into it into got, and warns
// on stderr either way.
func tarPod(got *bytes.Buffer) func(ctx context.Context, c *kubetest.Command) error {
	return func(_ context.Context, c *kubetest.Command) error {
		if c.Stderr != nil {
			_, _ = io.WriteString(c.Stderr, "tar: warning\n")
		}
		if c.Stdin != nil {
			_, err := io.CopyN(got, c.Stdin, copySize)
			return err
		}
		_, err := c.Stdout.Write(files())
		return err
	}
}

// The files of a copy are not in the recording: the line of the parent has their
// size and hash. What else the command says is recorded, and so is a command that
// is like a copy.
func TestFileTransferHashed(t *testing.T) {
	var got bytes.Buffer
	eachWay(t, tarPod(&got), func(t *testing.T, e *execEnv, protocol string) {
		got.Reset()
		for i, args := range [][]string{copyOut, copyRetry} {
			var out, errOut bytes.Buffer
			require.NoError(t, e.at.stream(t, protocol, execPath, command(args...), remotecommand.StreamOptions{Stdout: &out, Stderr: &errOut}))
			require.True(t, bytes.Equal(files(), out.Bytes()), "the files come whole")
			l := e.lines(t, i+1)[i]
			require.Equal(t, []any{sumOf(files()), int64(copySize), int64(0)}, []any{l.SHA256, l.RespBytes, l.ReqBytes})
			require.Equal(t, []string{"o:tar: warning\n"}, e.kids.opened()[i].events)
		}
		var errOut bytes.Buffer
		require.NoError(t, e.at.stream(t, protocol, execPath, command(copyIn...), remotecommand.StreamOptions{Stdin: bytes.NewReader(files()), Stdout: io.Discard, Stderr: &errOut}))
		require.True(t, bytes.Equal(files(), got.Bytes()), "the files come whole")
		l := e.lines(t, 3)[2]
		require.Equal(t, []any{sumOf(files()), int64(copySize), int64(0)}, []any{l.SHA256, l.ReqBytes, l.RespBytes})
		require.Equal(t, []string{"o:tar: warning\n"}, e.kids.opened()[2].events)
		require.Equal(t, "tar -xmf - -C /tmp", e.kids.opened()[2].req.Command)

		require.NoError(t, e.at.stream(t, protocol, execPath, command("tar", "cf", "-", "/var/log", "--verbose"), remotecommand.StreamOptions{Stdout: io.Discard}))
		require.True(t, string(files()) == e.kids.opened()[3].of("o:"), "recorded as any command")
		require.Equal(t, []any{"", int64(0)}, []any{e.lines(t, 4)[3].SHA256, e.lines(t, 4)[3].RespBytes})
	})
}

// A copy that broke, or whose command failed, has a size and no hash: it would name
// files nobody has.
func TestFileTransferBroken(t *testing.T) {
	for name, c := range map[string]struct {
		args       []string
		end        error
		told, line string
	}{
		"refused": {copyOut, &kubeproxy.StatusError{Code: 500, Reason: "InternalError", Message: "the container is gone"},
			"the container is gone", "the cluster refused the exec: 500 InternalError"},
		"failed out of the pod": {copyOut, &kubeproxy.ExitError{Code: 2}, "command terminated with exit code 2", "the copy ended with exit code 2"},
		"failed into the pod":   {copyIn, &kubeproxy.ExitError{Code: 2}, "command terminated with exit code 2", "the copy ended with exit code 2"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newExecEnv(t, (*execEnv).overTLS, func(_ context.Context, cmd *kubetest.Command) error {
				if cmd.Stdin != nil {
					_, _ = io.CopyN(io.Discard, cmd.Stdin, 4)
				} else {
					_, _ = io.WriteString(cmd.Stdout, "half")
				}
				return c.end
			})
			o := remotecommand.StreamOptions{Stdout: io.Discard}
			if c.args[1] == "-xmf" {
				o.Stdin = strings.NewReader("half")
			}
			require.EqualError(t, e.at.stream(t, "SPDY", execPath, command(c.args...), o), c.told)
			l := e.lines(t, 1)[0]
			require.Equal(t, []any{"", int64(4), c.line, "allow"}, []any{l.SHA256, l.ReqBytes + l.RespBytes, l.Error, l.Decision})
		})
	}
}

// What `kubectl cp` never sends, an input for a copy out of the pod, may be for a tar
// that is another program: such a command is recorded in both directions.
func TestFileTransferWithInputRecorded(t *testing.T) {
	script := func(_ context.Context, c *kubetest.Command) error { echo(c, len("a script")); return nil }
	eachWay(t, script, func(t *testing.T, e *execEnv, protocol string) {
		for i, args := range [][]string{copyOut, copyRetry} {
			require.NoError(t, e.at.stream(t, protocol, execPath, command(args...), remotecommand.StreamOptions{Stdin: strings.NewReader("a script"), Stdout: io.Discard}))
			k := e.kids.opened()[i]
			require.Equal(t, []string{"a script", "a script"}, []string{k.of("i:"), k.of("o:")})
			l := e.lines(t, i+1)[i]
			require.Equal(t, []any{"", int64(0), int64(0)}, []any{l.SHA256, l.ReqBytes, l.RespBytes})
		}
	})
}

// The files stop with the child, whoever still reads or writes them, and what passes
// is activity of the child.
func TestFileTransferEndsWithChild(t *testing.T) {
	ctx, cut := context.WithCancelCause(t.Context())
	touched := 0
	var got bytes.Buffer
	in, out, done := kubeproxy.CopyTap(gateway.WithActivity(ctx, func() { touched++ }), strings.NewReader("abcdef"), &got)
	b := make([]byte, 3)
	n, err := in.Read(b)
	require.NoError(t, err)
	require.Equal(t, "abc", string(b[:n]))
	_, err = out.Write([]byte("xy"))
	require.NoError(t, err)
	require.Equal(t, 2, touched)
	cut(reason("terminated"))
	n, err = in.Read(b)
	require.Zero(t, n)
	require.Equal(t, reason("terminated"), err)
	n, err = out.Write([]byte("z"))
	require.Zero(t, n)
	require.Equal(t, reason("terminated"), err)
	require.Equal(t, "xy", got.String())
	require.Equal(t, 2, touched)
	require.Equal(t, int64(5), done().RespBytes)

	in, _, done = kubeproxy.CopyTap(t.Context(), strings.NewReader("abcdef"), &got)
	done()
	_, err = in.Read(b)
	require.ErrorIs(t, err, io.ErrClosedPipe, "the line is written: nothing passes that it does not name")
}

// A session that may not transfer files refuses the command of every form of a copy,
// whatever streams it comes with and whether the restriction is of the session or of the
// child only.
func TestFileTransferRestricted(t *testing.T) {
	const refused = "werbot: file transfer is restricted for this session"
	restrictions := map[string]func(e *execEnv){
		"session": func(e *execEnv) { e.session.Restrictions = gateway.Restrictions{NoFileTransfer: true} },
		"child":   func(e *execEnv) { e.kids.restrict = gateway.Restrictions{NoFileTransfer: true} },
	}
	for of, restrict := range restrictions {
		t.Run(of, func(t *testing.T) {
			run := func(ctx context.Context, c *kubetest.Command) error {
				if c.Args[0] == "echo" {
					return shell(ctx, c)
				}
				return tarPod(&bytes.Buffer{})(ctx, c)
			}
			e := newExecEnv(t, (*execEnv).overTLS, run)
			in := []string{"tar", "--no-same-permissions", "--no-same-owner", "-xmf", "-", "-C", "/tmp"}
			type form struct {
				args       []string
				stdin, tty bool
			}
			ask := func(f form) error {
				o := remotecommand.StreamOptions{Stdout: io.Discard, Tty: f.tty}
				if f.stdin {
					o.Stdin = bytes.NewReader(files())
				}
				return e.at.stream(t, "WebSocket v5", execPath, command(f.args...), o)
			}
			forms := []form{{args: copyOut}, {args: copyRetry}, {args: copyIn, stdin: true}, {args: in, stdin: true},
				{args: copyOut, stdin: true}, {args: copyRetry, tty: true}, {args: copyIn}} // the last are no copy but for the restriction
			for _, f := range forms {
				require.NoError(t, ask(f), "positive control: %+v", f)
			}
			e.lines(t, len(forms))
			restrict(e)
			for _, f := range forms {
				require.EqualError(t, ask(f), refused, "%+v", f)
			}
			e.lines(t, 2*len(forms))
			require.Len(t, e.api.Requests(), len(forms))
			for _, l := range e.lines(t, 2*len(forms))[len(forms):] {
				require.Equal(t, []any{"deny", http.StatusForbidden, refused}, []any{l.Decision, l.Status, l.Error})
			}
			if of == "session" {
				require.Len(t, e.kids.opened(), len(forms), "no child opens for it")
			} else {
				for _, k := range e.kids.opened() {
					_, _ = k.end(t)
				}
			}
			e.requireRuns(t, "WebSocket v5")
		})
	}
}
