package auditlog_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/auditlog"
)

// TestActorKind: an actor is a user, none is the system.
func TestActorKind(t *testing.T) {
	id := uuid.New()
	assert.Equal(t, "user", auditlog.ActorKind(&id))
	assert.Equal(t, "system", auditlog.ActorKind(nil))
}
