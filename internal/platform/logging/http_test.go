package logging_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/logging"
)

func TestHTTP(t *testing.T) {
	redact := func(s string) string { return strings.ReplaceAll(s, "s3cret", "[redacted]") }
	for line, want := range map[string]string{
		"http: panic serving 127.0.0.1:1: s3cret\nstack":  "ERROR",
		"http2: panic serving 127.0.0.1:1: s3cret\nstack": "ERROR",
		"http: TLS handshake error from 127.0.0.1:1: EOF": "DEBUG",
	} {
		var buf bytes.Buffer
		logging.HTTP(logging.New(&buf, "debug", "json"), redact).Print(line)
		assert.Contains(t, buf.String(), `"level":"`+want+`"`, line)
		assert.NotContains(t, buf.String(), "s3cret")
	}
}
