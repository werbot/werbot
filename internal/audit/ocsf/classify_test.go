package ocsf

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClassifyMatchesMap: for an event of every row of the class table,
// Classify gives the class name, class_uid and activity_id Map writes.
func TestClassifyMatchesMap(t *testing.T) {
	for _, c := range classCases() {
		r, m := mapped(t, c.n)
		name, uid, activity, err := Classify(c.n)
		require.NoError(t, err, c.name)
		assert.Equal(t, r.Class, name, c.name)
		assert.EqualValues(t, m["class_uid"], uid, c.name)
		assert.EqualValues(t, m["activity_id"], activity, c.name)
	}
}
