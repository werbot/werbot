package recstore_test

import (
	"fmt"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeletePages: a call that asks for few entries a page deletes everything as
// DeletePrefix does, which asks for no number. A longer page than asked for ends
// it before a deletion.
func TestDeletePages(t *testing.T) {
	s, f := fakeStore(t)
	org := uuid.New()
	fill := func() {
		for i := range 5 {
			putObject(t, s, fmt.Sprintf("%s/s/%d", org, i), "x")
		}
	}
	asked := func(from int) (keys []string) {
		for _, r := range f.Requests()[from:] {
			if q, err := url.ParseQuery(r.Query); err == nil && (q.Has("versions") || q.Has("list-type")) {
				keys = append(keys, q.Get("max-keys"))
			}
		}
		return keys
	}
	fill()
	from := len(f.Requests())
	_, _, err := s.DeletePages(t.Context(), org.String()+"/", 2)
	require.Error(t, err)
	assert.Equal(t, 5, f.Count(""))
	assert.Equal(t, []string{"2"}, asked(from))

	f.PageSize = 2
	from = len(f.Requests())
	deleted, locked, err := s.DeletePages(t.Context(), org.String()+"/", 2)
	require.NoError(t, err)
	assert.Equal(t, [2]int{5, 0}, [2]int{deleted, locked})
	assert.Zero(t, f.Count(""))
	assert.Subset(t, []string{"2"}, asked(from))

	f.PageSize = 0
	fill()
	from = len(f.Requests())
	deleted, _, err = s.DeletePrefix(t.Context(), org.String()+"/")
	require.NoError(t, err)
	assert.Equal(t, 5, deleted)
	assert.Subset(t, []string{""}, asked(from))
}
