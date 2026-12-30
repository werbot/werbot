package tenancy_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/tenancy"
)

// ran is what tenancy.Middleware did with one job: whether the inner work
// ran, the organization it saw and what was logged.
type ran struct {
	inner  bool
	org    uuid.UUID
	hasOrg bool
	log    string
}

// work runs a job of kind with args through tenancy.Middleware over system.
func work(t *testing.T, system map[string]bool, kind, args string) (ran, error) {
	t.Helper()
	var buf bytes.Buffer
	var r ran
	mw := tenancy.Middleware(system, slog.New(slog.NewTextHandler(&buf, nil)))
	job := &rivertype.JobRow{ID: 7, Kind: kind, EncodedArgs: []byte(args)}
	err := mw.Work(t.Context(), job, func(ctx context.Context) error {
		r.inner = true
		r.org, r.hasOrg = tenancy.OrgFrom(ctx)
		return nil
	})
	r.log = buf.String()
	return r, err
}

func TestMiddlewareOrgJob(t *testing.T) {
	a := uuid.New()
	r, err := work(t, tenancy.SystemJobs, "audit.export", `{"org_id":"`+a.String()+`","sink_id":"`+uuid.NewString()+`"}`)
	require.NoError(t, err)
	assert.True(t, r.inner && r.hasOrg)
	assert.Equal(t, a, r.org, "the job runs in the organization of its args")

	r, err = work(t, tenancy.SystemJobs, "gateway.gc", `{"org_id":"`+a.String()+`"}`)
	require.NoError(t, err)
	assert.True(t, r.inner && r.hasOrg, "a system kind with org_id runs in that organization")
	assert.Equal(t, a, r.org)
}

func TestMiddlewareSystemJob(t *testing.T) {
	for _, args := range []string{`{}`, `null`} {
		r, err := work(t, tenancy.SystemJobs, "gateway.gc", args)
		require.NoError(t, err, args)
		assert.True(t, r.inner, args)
		assert.False(t, r.hasOrg, "a system job has no organization: %s", args)
	}
	r, err := work(t, map[string]bool{"t.tick": true}, "t.tick", `{}`)
	require.NoError(t, err)
	assert.True(t, r.inner && !r.hasOrg, "a kind of the given system set runs without an organization")
}

func TestMiddlewareJobWithoutOrgCancelled(t *testing.T) {
	r, err := work(t, tenancy.SystemJobs, "audit.export", `{"org_id":"`+uuid.NewString()+`"}`)
	require.NoError(t, err)
	require.True(t, r.inner, "control: the same kind with org_id runs")

	for _, args := range []string{`{}`, `null`, `[]`, `"x"`, `{"org_id":null}`, `{"org_id":"` + uuid.Nil.String() + `"}`,
		`{"org_id":"not-a-uuid"}`, `{"n":{"OrgID":"` + uuid.NewString() + `"}}`} {
		r, err := work(t, tenancy.SystemJobs, "audit.export", args)
		assert.False(t, r.inner, "the worker never runs: %s", args)
		var cancel *river.JobCancelError
		assert.True(t, errors.As(err, &cancel), "the job is cancelled: %s", args)
		assert.ErrorIs(t, err, tenancy.ErrJobWithoutOrg, args)
		assert.Contains(t, r.log, `msg="job without org" kind=audit.export id=7`, args)
	}
	r, err = work(t, map[string]bool{"t.tick": true}, "gateway.gc", `{}`)
	assert.False(t, r.inner, "a core system kind outside the given set is cancelled")
	assert.ErrorIs(t, err, tenancy.ErrJobWithoutOrg)
}

func TestOrgFrom(t *testing.T) {
	_, ok := tenancy.OrgFrom(t.Context())
	assert.False(t, ok, "no organization")
	_, ok = tenancy.OrgFrom(tenancy.WithOrg(t.Context(), uuid.Nil))
	assert.False(t, ok, "the nil uuid is no organization")
	a := uuid.New()
	org, ok := tenancy.OrgFrom(tenancy.WithOrg(t.Context(), a))
	assert.True(t, ok)
	assert.Equal(t, a, org)
}

func TestArgsOrg(t *testing.T) {
	a := uuid.New()
	org, ok := tenancy.ArgsOrg([]byte(`{"org_id":"` + a.String() + `","x":1}`))
	assert.True(t, ok)
	assert.Equal(t, a, org)
	for _, args := range []string{``, `{}`, `null`, `{"org_id":null}`, `{"org_id":"` + uuid.Nil.String() + `"}`, `{"org_id":1}`} {
		_, ok := tenancy.ArgsOrg([]byte(args))
		assert.False(t, ok, args)
	}
}
