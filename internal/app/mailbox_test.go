package app

import (
	"io"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// mailbox is an SMTP server on loopback that keeps the emails by their receiver.
type mailbox struct {
	slow  time.Duration // each email takes that long
	mu    sync.Mutex
	mails map[string][]received
}

type received struct{ subject, body string }

// startMailbox also returns the variables of a server that sends through it.
func startMailbox(t *testing.T) (m *mailbox, vars map[string]string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	m = &mailbox{mails: map[string][]received{}}
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(textproto.NewConn(nc))
		}
	}()
	host, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return m, map[string]string{"WERBOT_SMTP_HOST": host, "WERBOT_SMTP_PORT": port, "WERBOT_SMTP_FROM": "werbot@example.test"}
}

// serve answers one client, which gets a yes to everything.
func (m *mailbox) serve(c *textproto.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.PrintfLine("220 mailbox")
	var to []string
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		verb, rest, _ := strings.Cut(strings.ToUpper(line), " ")
		switch verb {
		case "RCPT":
			_, address, _ := strings.Cut(strings.ToLower(rest), "<")
			address, _, _ = strings.Cut(address, ">")
			to = append(to, address)
		case "DATA":
			_ = c.PrintfLine("354 go on")
			time.Sleep(m.slow)
			if err := m.keep(to, c.DotReader()); err != nil {
				_ = c.PrintfLine("554 %v", err)
				return
			}
			to = nil
		case "QUIT":
			_ = c.PrintfLine("221 bye")
			return
		}
		_ = c.PrintfLine("250 ok")
	}
}

func (m *mailbox) keep(to []string, r io.Reader) error {
	msg, err := mail.ReadMessage(r)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, address := range to {
		m.mails[address] = append(m.mails[address], received{msg.Header.Get("Subject"), string(body)})
	}
	return nil
}

// with are the emails whose body has text, by receiver.
func (m *mailbox) with(text string) map[string][]received {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string][]received{}
	for address, mails := range m.mails {
		for _, r := range mails {
			if strings.Contains(r.body, text) {
				out[address] = append(out[address], r)
			}
		}
	}
	return out
}
