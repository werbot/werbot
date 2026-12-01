package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRecordingRetentionSchedule(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, t0.Add(24*time.Hour), recordingRetentionSchedule.Next(t0))
}
