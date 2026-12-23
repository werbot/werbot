package kubeproxy_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/werbot/werbot/internal/gateway"
)

// The script of `kubectl cp --retries` is refused as a copy whatever its path is, but only
// one whose path a shell reads as just that is hashed: any other is recorded, or a command
// would hide in it.
func TestRetriedCopy(t *testing.T) {
	const (
		hashed   = "a copy, hashed"
		recorded = "a copy, recorded"
		other    = "no copy"
	)
	type script struct{ text, want string }
	scripts := []script{
		{"tar cf - /var/log | tail -c+0", hashed}, // kubectl 1.30 to 1.33
		{"tar cf - /var/log | tail -c+1048576", hashed},
		{"tar cf - data/a_b-c.d@1:2,3=4%5+6 | tail -c+0", hashed},
		{"tar cf - '/var/log' | tail -c+0", hashed}, // 1.34 to 1.37
		{`tar cf - '/it'\''s; a $(b) *' | tail -c+7`, hashed},
	}
	for _, path := range []string{ // what 1.30 sends for an odd path, or a client for a hidden command
		"/a b", "/a;id", "/a&id", "/a|id", "/a\nid", "/a>b", "/a<b", "/$(id)", "/`id`", "/$HOME", "/*", "/a?", "/[a]", "/{a,b}", "~", "~/a", "/a#b", "/a!b", `/a\b`,
		`/a"b"`, "/a'b'", "'/a", "'/a' '/b'", "'/a'/b", "-v", "'-v'", "--checkpoint-action=exec=id", "''", "", "/a | tail -c+0", "/\u00e9",
	} {
		scripts = append(scripts, script{"tar cf - " + path + " | tail -c+0", recorded})
	}
	for _, text := range []string{"tar cf - /a | tail -c+", "tar cf - /a | tail -c+0 ", "tar cf - /a | tail -c+0; id", "tar cf - /a | tail -c+0\nid", "tar cf - /a | tail -c+x",
		"tar cf - /a", "tar czf - /a | tail -c+0", " tar cf - /a | tail -c+0", "id; tar cf - /a | tail -c+0"} {
		scripts = append(scripts, script{text, other})
	}
	var got bytes.Buffer
	e := newExecEnv(t, (*execEnv).overTLS, tarPod(&got))
	run := func(text string) error {
		err := e.at.stream(t, "WebSocket v5", execPath, command("sh", "-c", text), remotecommand.StreamOptions{Stdout: io.Discard})
		<-e.over
		return err
	}
	for i, s := range scripts {
		require.NoError(t, run(s.text), "%q", s.text)
		l, k := e.lines(t, i+1)[i], e.kids.opened()[i]
		if s.want == hashed {
			require.Equal(t, []any{sumOf(files()), int64(copySize), ""}, []any{l.SHA256, l.RespBytes, k.of("o:")}, "%q", s.text)
			continue
		}
		require.Empty(t, l.SHA256, "%q", s.text)
		require.True(t, string(files()) == k.of("o:"), "%q is recorded", s.text)
	}

	e.kids.err = &gateway.CommandDeniedError{Err: gateway.ErrDenied, Message: "ask ops"}
	for _, s := range scripts {
		what := map[bool]string{true: "exec", false: "copy"}[s.want == other]
		require.EqualError(t, run(s.text), "werbot: "+what+" denied: ask ops", "%q", s.text)
	}
	e.kids.err = nil
	e.session.Restrictions = gateway.Restrictions{NoFileTransfer: true}
	for _, s := range scripts {
		if s.want == other {
			require.NoError(t, run(s.text), "%q", s.text)
			continue
		}
		require.EqualError(t, run(s.text), "werbot: file transfer is restricted for this session", "%q", s.text)
	}
}
