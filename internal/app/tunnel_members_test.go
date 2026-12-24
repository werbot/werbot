package app

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/identity"
)

// TestSupportUsers: everybody who is support in the members or in the list is left out, once,
// and a regular member is not.
func TestSupportUsers(t *testing.T) {
	regular, both, first, second, listed := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	ms := []identity.OrgMember{{UserID: regular}, {UserID: both, Support: true}, {UserID: first, Support: true}, {UserID: second, Support: true}}
	assert.Equal(t, []uuid.UUID{listed, both, first, second}, supportUsers(ms, []uuid.UUID{listed, both}))
	assert.Empty(t, supportUsers(ms[:1], nil))
}
