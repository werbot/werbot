package orglife

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// notFinished is the refusal of a start while another export is not finished.
const notFinished = "failed_precondition: an export of the organization is not finished yet: failed precondition"

// TestStartExportUnfinished: an export that waits or runs refuses the next one
// however old it is, and also when a newer one failed. When it is over the next one
// can start. One of B does not count.
func TestStartExportUnfinished(t *testing.T) {
	r, h := newStartRig(t)
	r.exec(t, "UPDATE org_export SET created_at = now() - interval '25 hours' WHERE id = $1", r.ofB.ExportID)
	require.Equal(t, "pending", one[string](t, r.rig, "SELECT status FROM org_export WHERE id = $1", r.ofB.ExportID))
	x, err := start(owner(t, r.a), h)
	require.NoError(t, err, "control")
	id := uuid.MustParse(x.GetId())
	for _, age := range []string{"25 hours", "1 minute", "9 days"} {
		for _, status := range []string{"pending", "running"} {
			r.exec(t, "UPDATE org_export SET status = $2, created_at = now() - $3::text::interval WHERE id = $1", id, status, age)
			_, err = start(owner(t, r.a), h)
			require.EqualError(t, err, notFinished, "%s for %s", status, age)
		}
	}
	r.exec(t, "INSERT INTO org_export (org_id, status, failure_code) VALUES ($1, 'failed', 'timeout')", r.a.ID)
	_, err = start(owner(t, r.a), h)
	require.EqualError(t, err, notFinished)
	assert.Equal(t, "2 1 1", r.started(t), "and the failed one")

	r.exec(t, "UPDATE org_export SET status = 'ready', store = 'fs', enc_key = 'x', object_key = 'x', expires_at = now() + interval '1 day' WHERE id = $1", id)
	_, err = start(owner(t, r.a), h)
	require.NoError(t, err)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(func() error { _, err := start(owner(t, r.b), h); return err }()), "B waits for its own")
}
