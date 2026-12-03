package version

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestString(t *testing.T) {
	v, c, d := Version, Commit, BuildDate
	t.Cleanup(func() { Version, Commit, BuildDate = v, c, d })
	Version, Commit, BuildDate = "1.1.0", "abc", "d"
	assert.Equal(t, "werbot 1.1.0 (commit abc, built d)", String())
}
