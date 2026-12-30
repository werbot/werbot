package cedarindex

import (
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddFields(t *testing.T) {
	rec := cedar.RecordMap{"kind": cedar.String("http")}
	require.NoError(t, AddFields(rec, map[string]any{"verb": "get", "dry_run": true, "size": int64(-1), "keys": []string{"b", "a"}, "none": []string(nil)}))
	want := cedar.NewRecord(cedar.RecordMap{"kind": cedar.String("http"), "verb": cedar.String("get"), "dry_run": cedar.True,
		"size": cedar.Long(-1), "keys": cedar.NewSet(cedar.String("a"), cedar.String("b")), "none": cedar.NewSet()})
	assert.True(t, want.Equal(cedar.NewRecord(rec)), "got %v", rec)

	for _, v := range []any{1, 1.5, nil, []byte("x")} {
		assert.ErrorContains(t, AddFields(cedar.RecordMap{}, map[string]any{"size": v}), `context field "size" has unsupported type`)
	}
}
