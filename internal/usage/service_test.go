package usage

import (
	"context"
	"math"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

func as(tn dbtest.Tenant, user uuid.UUID, role string) context.Context {
	return principal.With(context.Background(), principal.Principal{UserID: user, OrgID: tn.ID, Role: role})
}

func getUsage(ctx context.Context, s *Service, from, to *time.Time) (*werbotv1.GetUsageResponse, error) {
	req := &werbotv1.GetUsageRequest{}
	if from != nil {
		req.From = timestamppb.New(*from)
	}
	if to != nil {
		req.To = timestamppb.New(*to)
	}
	res, err := s.GetUsage(ctx, connect.NewRequest(req))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// subjects renders the answer as "kind id name last_day".
func subjects(res *werbotv1.GetUsageResponse) (out []string) {
	for _, s := range res.GetSubjects() {
		out = append(out, s.GetKind()+" "+s.GetId()+" "+s.GetName()+" "+s.GetLastDay())
	}
	return out
}

func TestGetUsage(t *testing.T) {
	e := newEnv(t)
	now := time.Now().UTC() // read once: no assertion below moves with the clock
	e.lastMonth(t, now)
	s := NewService(e.pool, 30)
	owner := as(e.a, e.a.Owner, principal.RoleOwner)
	ago := func(days int) *time.Time { d := now.AddDate(0, 0, -days); return &d }
	line := func(kind Kind, id uuid.UUID, days int) string {
		return string(kind) + " " + id.String() + " " + e.a.Name + " " + ago(days).Format(time.DateOnly)
	}

	// Without a start the period is the 30 days of the limits: the member, 30
	// days ago, is out of it. B's owner is never in A's answer.
	got, err := getUsage(owner, s, nil, &now)
	require.NoError(t, err)
	assert.Equal(t, int64(2), got.GetHumans())
	assert.Equal(t, int64(1), got.GetAgents())
	assert.Equal(t, []string{line(KindHuman, e.a.Owner, 1), line(KindHuman, e.a.Admin, 29), line(KindAgent, e.a.Agent, 2)}, subjects(got))
	byAdmin, err := getUsage(as(e.a, e.a.Admin, principal.RoleAdmin), s, nil, &now)
	require.NoError(t, err)
	assert.Equal(t, subjects(got), subjects(byAdmin))
	other, err := getUsage(as(e.b, e.b.Owner, principal.RoleOwner), s, nil, &now)
	require.NoError(t, err)
	assert.Equal(t, int64(1), other.GetHumans(), "B's own")
	// No end at all: today. Only rows away from the edge are certain.
	today, err := getUsage(owner, s, nil, nil)
	require.NoError(t, err)
	assert.Subset(t, subjects(today), []string{line(KindHuman, e.a.Owner, 1), line(KindAgent, e.a.Agent, 2)})

	year1 := time.Date(1, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name           string
		from, to       *time.Time
		humans, agents int64
	}{
		{"from only: to is now", ago(30), nil, 3, 1},
		{"to only: 30 days up to it", nil, ago(29), 2, 0},
		{"one day", ago(3), ago(3), 1, 0},
		{"400 days", ago(399), &now, 3, 1},
		{"an end in year 1 is a value, not left out", nil, &year1, 0, 0},
	} {
		got, err := getUsage(owner, s, c.from, c.to)
		require.NoError(t, err, c.name)
		assert.Equal(t, [2]int64{c.humans, c.agents}, [2]int64{got.GetHumans(), got.GetAgents()}, c.name)
	}

	for _, c := range []struct {
		from, to *time.Time
		message  string
	}{
		{ago(400), &now, "period must not exceed 400 days"},
		{&year1, nil, "period must not exceed 400 days"},
		{ago(1), ago(2), "to must not be before from"},
		{ago(-2), nil, "to must not be before from"},
	} {
		_, err := getUsage(owner, s, c.from, c.to)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), c.message)
		assert.ErrorContains(t, err, c.message)
	}
}

// TestGetUsageTimestamps: a timestamp outside its range is refused, at either
// end.
func TestGetUsageTimestamps(t *testing.T) {
	e := newEnv(t)
	s := NewService(e.pool, 30)
	owner := as(e.a, e.a.Owner, principal.RoleOwner)
	_, err := s.GetUsage(owner, connect.NewRequest(&werbotv1.GetUsageRequest{To: timestamppb.Now()}))
	require.NoError(t, err, "control")

	for _, seconds := range []int64{1 << 48, 1 << 50, math.MaxInt64, -300_000_000_000} {
		bad := &timestamppb.Timestamp{Seconds: seconds}
		for name, req := range map[string]*werbotv1.GetUsageRequest{
			"from": {From: bad}, "to": {To: bad}, "both": {From: bad, To: bad},
		} {
			_, err := s.GetUsage(owner, connect.NewRequest(req))
			assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%s %d: %v", name, seconds, err)
		}
	}
}

// TestPeriod: the default start is the 30th UTC day up to the end, on either
// side of midnight, and 400 days is the longest period.
func TestPeriod(t *testing.T) {
	s := NewService(nil, 30)
	for now, first := range map[string]string{
		"2027-03-01T23:59:59Z":      "2027-01-31",
		"2027-03-02T00:00:01Z":      "2027-02-01",
		"2027-03-02T00:30:00+03:00": "2027-01-31", // still 1 March in UTC
	} {
		at, err := time.Parse(time.RFC3339, now)
		require.NoError(t, err)
		from, to, err := s.period(nil, nil, at)
		require.NoError(t, err)
		assert.Equal(t, at, to, now)
		assert.Equal(t, first, from.UTC().Format(time.DateOnly), now)
		from, _, err = s.period(nil, &at, time.Time{})
		require.NoError(t, err)
		assert.Equal(t, first, from.UTC().Format(time.DateOnly), "to only: "+now)
	}

	for _, now := range []time.Time{time.Date(2027, 3, 1, 23, 59, 59, 0, time.UTC), time.Date(2027, 3, 2, 0, 0, 1, 0, time.UTC)} {
		first := now.Truncate(24*time.Hour).AddDate(0, 0, -399) // the 400th day up to now
		_, _, err := s.period(&first, nil, now)
		assert.NoError(t, err, now)
		early := first.Add(-time.Second)
		_, _, err = s.period(&early, nil, now)
		assert.ErrorContains(t, err, "period must not exceed 400 days", now)
		_, _, err = s.period(&now, &now, now)
		assert.NoError(t, err, now)
		before := now.Add(-time.Second)
		_, _, err = s.period(&now, &before, now)
		assert.ErrorContains(t, err, "to must not be before from", now)
	}
}

// TestGetUsageRefused: only an owner or admin reads usage, never an agent
// token.
func TestGetUsageRefused(t *testing.T) {
	e := newEnv(t)
	s := NewService(e.pool, 30)
	owner := as(e.a, e.a.Owner, principal.RoleOwner)
	_, err := getUsage(owner, s, nil, nil)
	require.NoError(t, err, "control")

	agent, _ := principal.From(owner)
	agent.AgentID, agent.RunID = &e.a.Agent, &e.a.AgentRun
	for name, c := range map[string]struct {
		ctx  context.Context
		code connect.Code
	}{
		"member":      {as(e.a, e.a.Member, principal.RoleMember), connect.CodePermissionDenied},
		"agent token": {principal.With(context.Background(), agent), connect.CodePermissionDenied},
		"no session":  {context.Background(), connect.CodeUnauthenticated},
	} {
		_, err := getUsage(c.ctx, s, nil, nil)
		assert.Equal(t, c.code, connect.CodeOf(err), name)
	}
}
