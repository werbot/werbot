package dbproxy

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go"
	"github.com/stretchr/testify/require"
)

// TestArgsReaderPeaks: a reader drops the object map of a depth that held
// more than maxReusedMembers or twice the members of the object read now,
// since NewRecord clones a map with the capacity of its most members.
func TestArgsReaderPeaks(t *testing.T) {
	inner := func(n int) json.RawMessage {
		ms := make([]string, n)
		for i := range ms {
			ms[i] = `"k` + strconv.Itoa(i) + `":1`
		}
		return json.RawMessage(`{"o":{` + strings.Join(ms, ",") + `}}`)
	}
	a := readers.New().(*argsReader)
	for _, step := range []struct {
		members int
		kept    bool
	}{{40, true}, {25, true}, {19, false}, {3, true}, {maxReusedMembers + 1, false}} {
		r, err := a.convert(inner(step.members))
		require.NoError(t, err)
		o, _ := r.Get("o")
		require.Equal(t, step.members, o.(cedar.Record).Len())
		require.Equal(t, step.kept, a.maps[2] != nil, step.members)
	}
}
