package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/logging"
)

// TestWithOrg: a line has the organization of its context, also from a logger with attributes.
func TestWithOrg(t *testing.T) {
	type key struct{}
	var buf bytes.Buffer
	l := logging.WithOrg(logging.New(&buf, "info", "json"), func(ctx context.Context) uuid.UUID {
		org, _ := ctx.Value(key{}).(uuid.UUID)
		return org
	})
	line := func() (rec map[string]any) {
		defer buf.Reset()
		require.NoError(t, json.Unmarshal(buf.Bytes(), &rec))
		return rec
	}
	org := uuid.New()
	ctx := context.WithValue(t.Context(), key{}, org)

	l.InfoContext(ctx, "x", "k", "v")
	rec := line()
	assert.Equal(t, org.String(), rec[logging.OrgKey])
	assert.Equal(t, "v", rec["k"])
	l.With("k", "v").InfoContext(ctx, "x")
	assert.Equal(t, org.String(), line()[logging.OrgKey])
	l.WithGroup("g").InfoContext(ctx, "x")
	assert.Equal(t, map[string]any{logging.OrgKey: org.String()}, line()["g"])

	l.InfoContext(t.Context(), "x")
	assert.NotContains(t, line(), logging.OrgKey)
	l.DebugContext(ctx, "hidden")
	assert.Empty(t, buf.String(), "the level still counts")
}
