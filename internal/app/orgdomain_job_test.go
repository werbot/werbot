package app

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOrgDomainCheckRegistered: newServices registers the org_domain.check
// worker (tenancy.SystemJobs lets it run without an organization:
// TestCoreJobKindsClassified).
func TestOrgDomainCheckRegistered(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	require.Contains(t, registeredKinds(t, s.d.workers), "org_domain.check")
}
