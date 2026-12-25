package logging

import (
	"context"
	"log"
	"log/slog"
	"strings"
)

// HTTP is the ErrorLog of an http.Server or a proxy of a listener or session:
// a panic at Error, which no log level may hide, everything else, such as the
// failed handshake of a port scanner, at Debug. redact, unless nil, takes the
// secrets out of each line: a panic value can hold what the handler worked on.
func HTTP(l *slog.Logger, redact func(string) string) *log.Logger {
	return log.New(httpLog{l, redact}, "", 0)
}

type httpLog struct {
	l      *slog.Logger
	redact func(string) string
}

func (h httpLog) Write(p []byte) (int, error) {
	text, level := strings.TrimSuffix(string(p), "\n"), slog.LevelDebug
	if strings.HasPrefix(text, "http: panic serving ") || strings.HasPrefix(text, "http2: panic serving ") {
		level = slog.LevelError
	}
	if h.redact != nil {
		text = h.redact(text)
	}
	h.l.Log(context.Background(), level, text)
	return len(p), nil
}
