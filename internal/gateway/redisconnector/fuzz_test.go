package redisconnector

import (
	"bufio"
	"bytes"
	"slices"
	"testing"

	"github.com/werbot/werbot/internal/connector/redis"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// FuzzRESP feeds arbitrary bytes to every RESP reader of the connector:
// copyReply reads no more than it got and, without a limit, sends exactly
// what it read unless a database error was re-prefixed; with a limit it
// still sends one well-formed reply. Every command the client reader
// parses keeps its args through FormatArgs and SplitArgs and through the
// canonical RESP the database gets, and the classifier and ReadReply
// never panic.
func FuzzRESP(f *testing.F) {
	for _, s := range []string{
		"+OK\r\n", "$5\r\nhello\r\n", "*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", "%1\r\n+a\r\n:1\r\n", "|1\r\n+k\r\n+v\r\n>2\r\n+a\r\n+b\r\n",
		"-ERR werbot: approval required a: b; rerun after approval\r\n", "!9\r\nERR boom!\r\n", "=7\r\ntxt:abc\r\n", "$?\r\n",
		"PING\r\nSET a \"b c\"\r\n", "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$2\r\n\x00\xff\r\n", "*1\r\n*1\r\n*1\r\n:1\r\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		copyAll(t, data, nil)
		copyAll(t, data, &replyLimit{max: 32, resp3: true})
		copyAll(t, data, &replyLimit{resp3: true, mask: func(p []byte) []byte { return p }})
		commands(t, data)
		_, _ = redis.ReadReply(bufio.NewReader(bytes.NewReader(data)))
	})
}

// copyAll copies the replies of data until the first error. Without a
// limit (an identity mask at most) every reply arrives as it was sent.
func copyAll(t *testing.T, data []byte, lim *replyLimit) {
	r := bufio.NewReader(bytes.NewReader(data))
	read := int64(0)
	for {
		var out bytes.Buffer
		w := bufio.NewWriter(&out)
		_, n, err := copyReply(w, r, lim)
		_ = w.Flush()
		if read += n; read > int64(len(data)) {
			t.Fatalf("read %d bytes of %d", read, len(data))
		}
		if err != nil || n == 0 {
			return
		}
		checkSent(t, data[read-n:read], out.Bytes(), lim == nil || lim.max == 0)
	}
}

// checkSent requires sent to be one complete reply and, when exact, the
// reply in as it was (unless a database error was re-prefixed).
func checkSent(t *testing.T, in, sent []byte, exact bool) {
	if exact && !bytes.Equal(sent, in) && !bytes.Contains(bytes.ToLower(in), gatewayPrefix) {
		t.Fatalf("copied %q as %q", in, sent)
	}
	if _, m, err := copyReply(bufio.NewWriter(&bytes.Buffer{}), bufio.NewReader(bytes.NewReader(sent)), nil); err != nil || m != int64(len(sent)) {
		t.Fatalf("sent %q, not one reply: %v", sent, err)
	}
}

// commands checks every command the client reader parses from data.
func commands(t *testing.T, data []byte) {
	rd := newReader(bufio.NewReaderSize(bytes.NewReader(data), bufSize))
	for {
		args, err := rd.next()
		if err != nil {
			return
		}
		text := redis.FormatArgs(args)
		back, err := redis.SplitArgs(text)
		if err != nil || !slices.EqualFunc(back, args, bytes.Equal) {
			t.Fatalf("args %q came back as %q (%v)", args, back, err)
		}
		again, err := newReader(bufio.NewReader(bytes.NewReader(redis.AppendCommand(nil, args)))).next()
		if err != nil || !slices.EqualFunc(again, args, bytes.Equal) {
			t.Fatalf("args %q forwarded as %q (%v)", args, again, err)
		}
		_ = redis.Classifier{}.Classify(text, sqlclass.Options{})
	}
}
