package kubeproxy_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/platform/shellclass"
)

var web = kubeproxy.PodStream{Namespace: "default", Pod: "web", Verb: "exec"}

func textOf(args ...string) string {
	text, _ := kubeproxy.ExecTexts(web, url.Values{"command": args})
	return text
}

// The rules read the text of a command as what runs: the program with exactly its
// arguments, which no shell expands. What the analysis cannot tell is opaque.
func TestExecTextAnalysed(t *testing.T) {
	c, err := shellclass.New(nil)
	require.NoError(t, err)
	const read, write, destructive, opaque, secrets = "read", "write", "destructive", "opaque", "secrets"
	for _, tc := range []struct {
		args    []string
		classes []string
		paths   []string
	}{
		{[]string{"cat", "/a b"}, []string{read}, []string{"/a b"}},
		{[]string{"cat", "/a;rm -rf /b"}, []string{read}, []string{"/a;rm -rf /b"}},
		{[]string{"cat", "/$(rm -rf b)"}, []string{read}, []string{"/$(rm -rf b)"}},
		{[]string{"cat", "/`id`$HOME"}, []string{read}, []string{"/`id`$HOME"}},
		{[]string{"cat", `/it's "a"`}, []string{read}, []string{`/it's "a"`}},
		{[]string{"cat", `/a\b`}, []string{read}, []string{`/a\b`}},
		{[]string{"cat", "/a>/b", "|", "&&", "tee", "/c"}, []string{opaque, read}, []string{"/a>/b", "/c"}}, // names of files, some relative
		{[]string{"cat", "/*", "/{a,b}", "/a?"}, []string{read}, []string{"/*", "/a?", "/{a,b}"}},           // no glob: the names themselves
		{[]string{"cat", "~"}, []string{opaque, read}, nil},                                                 // a file "~" of the working folder
		{[]string{"cat", "/a", "#", "/b"}, []string{opaque, read}, []string{"/a", "/b"}},                    // no comment
		{[]string{"echo", "rm -rf /"}, []string{read}, nil},
		{[]string{"echo", "rm", "-rf", "/"}, []string{read}, []string{"/"}}, // any word that looks like a path is one
		{[]string{"echo", ""}, []string{read}, nil},
		{[]string{"echo", "a\nrm -rf /"}, []string{read}, nil},
		{[]string{"", "ls"}, []string{opaque}, nil},
		{[]string{"rm", "-rf", "/a b"}, []string{destructive}, []string{"/a b/**"}},
		{[]string{"rm -rf /"}, []string{opaque}, nil}, // one program of that name

		{[]string{"A=b", "ls"}, []string{opaque}, nil}, // a program "A=b"
		{[]string{"A=b"}, []string{opaque}, nil},
		{[]string{"PATH+=/x", "ls"}, []string{opaque}, nil},
		{[]string{"env", "A=b c", "rm", "-rf", "/x"}, []string{destructive}, []string{"/x/**"}},
		{[]string{"if"}, []string{opaque}, nil},
		{[]string{"if", "true", "then", "ls", "fi"}, []string{opaque}, nil},
		{[]string{"!", "ls"}, []string{opaque}, nil},
		{[]string{"{", "ls", "}"}, []string{opaque}, nil},
		{[]string{"function", "ls", "ls"}, []string{opaque}, nil},
		{[]string{"coproc", "ls"}, []string{opaque, read}, nil},
		{[]string{"export", "A=b"}, []string{opaque}, nil},
		{[]string{"eval", "ls"}, []string{opaque}, nil},
		{[]string{"cd", "/x"}, []string{read}, nil}, // the program of POSIX: it changes nothing
		{[]string{"time", "rm", "-rf", "/x"}, []string{destructive}, []string{"/x/**"}},
		{[]string{"time", "-o", "/x", "ls"}, []string{opaque}, nil},

		{[]string{"sh", "-c", "ls /a\nrm -rf /b"}, []string{destructive, read}, []string{"/a", "/b/**"}},
		{[]string{"sh", "-c", "cat /a\r\nrm -rf /b"}, []string{opaque}, nil},
		{[]string{"sh", "-c", "echo a \\\r\nrm -rf /b"}, []string{opaque}, nil},
		{[]string{"cat\r"}, []string{opaque}, nil},
		{[]string{"cat", "/a\u202eb"}, []string{opaque, read}, nil},
		{[]string{"cat", "/etc/shadow"}, []string{read, secrets}, []string{"/etc/shadow"}},
		{[]string{"sh"}, []string{opaque}, nil},
		{[]string{"sh", "-c", "rm -rf /b", "sh", "ls"}, []string{destructive}, []string{"/b/**"}},
	} {
		text := textOf(tc.args...)
		a, _, _ := c.AnalyzePlaceless(text, shellclass.PathSet{})
		classes, paths := a.Strings()
		assert.Subset(t, tc.classes, classes, "%q as %s", tc.args, text)
		assert.Subset(t, classes, tc.classes, "%q as %s", tc.args, text)
		assert.Equal(t, tc.paths, paths, "%q as %s", tc.args, text)
	}
}

// An attach has no command: no program is known, so it is opaque.
func TestAttachTextOpaque(t *testing.T) {
	p := web
	p.Verb = "attach"
	text, approval := kubeproxy.ExecTexts(p, url.Values{"command": {"ls"}, "container": {"app"}, "tty": {"1"}})
	require.Equal(t, "attach", text)
	require.Equal(t, `attach to namespace "default", pod "web", container "app", with a terminal, without input`, approval)
	c, err := shellclass.New(nil)
	require.NoError(t, err)
	require.Equal(t, []shellclass.Class{shellclass.Opaque}, c.Classify(text, ""))
}

// The approvers read where a command runs, whether it has a terminal and an input, and
// what it is.
func TestApprovalText(t *testing.T) {
	for want, q := range map[string]string{
		`exec in namespace "default", pod "web", container "app", without a terminal, with input: rm /x`:                         "command=rm&command=/x&container=app&stdin=1",
		`exec in namespace "default", pod "web", container not named, the default one, without a terminal, without input: rm /x`: "command=rm&command=/x",
		`exec in namespace "default", pod "web", container not named, the default one, with a terminal, with input: sh`:          "command=sh&tty=1&stdin=1",
	} {
		v, err := url.ParseQuery(q)
		require.NoError(t, err)
		_, got := kubeproxy.ExecTexts(web, v)
		require.Equal(t, want, got)
	}
}

// Two requests that differ in the place, the terminal, the input or the command never have the
// same text for the approvers, whatever their client wrote, and the text is one line
// of characters a reader sees.
func TestApprovalTextUnambiguous(t *testing.T) {
	odd := []string{"", "a", "web", "a b", "a\nexec in namespace \"b\"", "a\r", "a\t", `a"`, `a\"`, `a\`, "a'", `a\'`, `a", pod "b`, "<b>a</b>", "a\u202eb", "a\u2066b",
		"a\u200bb", "a\u0085b", "a\u2028b", "a\x1b[1Ab", "a\x7f", `a\n`, `$'a\n'`, "not named, the default one", `"not named, the default one"`,
		"without a terminal: ls", "é", "e\u0301", "\u00e9 ", "\ufffd", "\U000e0041", "a\u3164b", "a\u115fb", "a\uffa0b", "a\ufe0fb", "a\u034fb", "a\u2800b", "a\u180bb"}
	seen := map[string]string{}
	check := func(p kubeproxy.PodStream, q url.Values) {
		_, text := kubeproxy.ExecTexts(p, q)
		key := fmt.Sprintf("%q %q", p, q)
		if other, dup := seen[text]; dup {
			require.Equal(t, other, key, "one text: %q", text)
		}
		seen[text] = key
		require.Equal(t, -1, strings.IndexFunc(text, func(r rune) bool { return r != ' ' && !unicode.IsPrint(r) }), "%q", text)
		require.False(t, strings.ContainsAny(text, "\u3164\u115f\uffa0\ufe0f\u034f\u2800\u180b"), "%q", text)
	}
	for _, a := range odd {
		for _, b := range odd {
			for _, q := range []url.Values{{"command": {a, b}}, {"command": {a + " " + b}}, {"command": {"ls"}, "container": {a + b}}, {"command": {a}, "container": {b}},
				{"command": {a}, "container": {b}, "tty": {"1"}}, {"command": {a}, "container": {b}, "stdin": {"1"}}} {
				if q["command"][0] == "" && len(q["command"]) == 1 { // refused
					continue
				}
				if q.Get("container") == "" { // the same as none
					q.Del("container")
				}
				check(web, q)
			}
			check(kubeproxy.PodStream{Namespace: a, Pod: b, Verb: "exec"}, url.Values{"command": {"ls"}, "container": {"app"}})
			check(kubeproxy.PodStream{Namespace: a, Pod: b, Verb: "attach"}, url.Values{"container": {"app"}})
		}
	}
	require.Greater(t, len(seen), 3000)
}
