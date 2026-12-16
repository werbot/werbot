package secrets

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk/secrets"
)

// ResolveEach answers every ref on its own: a ref that fails is nil with
// its error, the others keep their values, all from one FetchBatch.
func TestResolveEach(t *testing.T) {
	resetKinds()
	t.Cleanup(resetKinds)
	r := newKindResolver(licensed, snapshotStore("main", "batch"))
	refs := []string{"batch://main/a", "batch://main/b", "batch://main/c"}
	vals, _, errs := r.ResolveEach(t.Context(), refs, nil)
	require.Equal(t, []error{nil, nil, nil}, errs, "control: every ref resolves")
	require.Equal(t, "v:b", string(vals[1]))

	batchKind.set("b", "", fmt.Errorf("%w: status 404", secrets.ErrNotFound))
	vals, fs, errs := r.ResolveEach(t.Context(), refs, nil)
	require.ErrorIs(t, errs[1], secrets.ErrNotFound)
	assert.Nil(t, vals[1], "no value of a failed ref")
	assert.Equal(t, "credential reference not found", fs[1].Error)
	assert.NoError(t, errs[0])
	assert.NoError(t, errs[2])
	assert.Equal(t, []string{"v:a", "v:c"}, []string{string(vals[0]), string(vals[2])}, "the other refs keep their values")
	_, batches, _ := batchKind.calls()
	assert.Len(t, batches, 2, "one FetchBatch per call")
}
