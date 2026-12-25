package app

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/logging"
)

// A server role that runs inside another process, as in a test, leaves the
// default logger of that process alone; TestProcessLog covers the binary.
func TestSetDefaultLogOnlyInABinary(t *testing.T) {
	before := slog.Default()
	setDefaultLog(context.Background(), logging.New(io.Discard, "info", "json"))
	assert.Same(t, before, slog.Default())
}
