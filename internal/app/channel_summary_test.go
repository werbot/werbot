package app

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// chatChannel is an approval channel that refuses the next calls, as a vendor that asks to
// wait, and keeps what it gets then.
type chatChannel struct {
	kind   string
	mu     sync.Mutex
	refuse int
	got    []sdk.Notification
}

func (c *chatChannel) Kind() string       { return c.kind }
func (*chatChannel) Feature() sdk.Feature { return sdk.FeatureChatOps }
func (c *chatChannel) Notify(_ context.Context, n sdk.Notification) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refuse > 0 {
		c.refuse--
		return "", errors.New("too many requests")
	}
	c.got = append(c.got, n)
	return "ref", nil
}

// of is what c has got of kind.
func (c *chatChannel) of(kind string) (out []sdk.Notification) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.got {
		if n.Kind == kind {
			out = append(out, n)
		}
	}
	return out
}

// refuses makes c refuse the next n calls.
func (c *chatChannel) refuses(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuse = n
}

// refusals is how many calls c still refuses.
func (c *chatChannel) refusals() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refuse
}

// module is a module that adds c.
func (c *chatChannel) module() sdk.Module {
	return sdk.Module{Name: c.kind, Features: []sdk.Feature{sdk.FeatureChatOps}, Init: func(_ context.Context, h sdk.Host) error {
		h.AddApprovalChannel(c)
		return nil
	}}
}

// TestChannelSummaryDelivery: a summary goes to its channel alone. One that the channel
// refuses is tried again and is not lost, and the other channel gets its own meanwhile.
func TestChannelSummaryDelivery(t *testing.T) {
	slack, teams := &chatChannel{kind: "slack"}, &chatChannel{kind: "teams"}
	r := newChannelRig(t, slack.module(), teams.module())
	dbtest.Unchanged(t, r.sys, dbtest.NewFullTenant(t, r.sys, "b").ID)
	for range 3 {
		r.request(t, "x")
	}
	for _, c := range []*chatChannel{slack, teams} {
		require.Eventually(t, func() bool { return len(c.of(sdk.NotifyApproval)) == 3 }, 20*time.Second, 20*time.Millisecond, c.kind)
	}
	slack.refuses(1)
	before := r.jobs(t)
	var who string
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT login FROM users WHERE id = $1", r.f.MemberID).Scan(&who))
	send := func(channel, waits string, to ...uuid.UUID) sdk.Notification {
		ev := access.ChannelEvent{Kind: sdk.NotifyRequestsWaiting, OrgID: r.f.OrgID, Recipients: to, Channel: channel, RequesterID: r.f.MemberID}
		require.NoError(t, dbx.InOrg(t.Context(), r.pool, r.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
			return accessChannels{r.s}.EnqueueTx(t.Context(), tx, ev)
		}))
		return sdk.Notification{OrgID: ev.OrgID, Kind: ev.Kind, Recipients: ev.Recipients, Title: "Requests of " + who,
			Text: "Requests of " + who + " that wait for " + waits + ": 3. Decide them in Werbot. No break-glass access is among them: each has a message of its own.",
			URL:  "https://werbot.test/activity/requests?tab=to_approve"}
	}
	toSlack, toTeams := send("slack", "you", r.f.AdminID), send("teams", "a decision")
	send("irc", "you", r.f.AdminID)
	assert.Equal(t, before+2, r.jobs(t), "one for each channel, none for one that is gone")
	for _, c := range []struct {
		ch   *chatChannel
		want sdk.Notification
	}{{teams, toTeams}, {slack, toSlack}} {
		require.Eventually(t, func() bool { return len(c.ch.of(c.want.Kind)) > 0 }, 20*time.Second, 20*time.Millisecond, c.ch.kind)
		assert.Equal(t, []sdk.Notification{c.want}, c.ch.of(c.want.Kind))
	}
	assert.Zero(t, slack.refusals(), "control: slack has refused once")
}

// TestEmergencyBeforeRequests: a channel works what tells of a break-glass access before the
// messages of the requests that wait in its queue and before their summaries.
func TestEmergencyBeforeRequests(t *testing.T) {
	r := newChannelRig(t, quietModule)
	_, err := r.sys.Exec(t.Context(), "UPDATE approval_policy SET break_glass = true WHERE org_id = $1", r.f.OrgID)
	require.NoError(t, err)
	r.request(t, "deploy")
	_, err = r.s.Access.CreateRequest(t.Context(), r.f.Principal(r.f.MemberID), access.CreateRequestInput{ResourceID: &r.f.ResourceID,
		Duration: time.Hour, Reason: "outage", BreakGlass: true})
	require.NoError(t, err)
	require.NoError(t, dbx.InOrg(t.Context(), r.pool, r.f.OrgID, uuid.Nil, func(tx pgx.Tx) error {
		return accessChannels{r.s}.EnqueueTx(t.Context(), tx, access.ChannelEvent{Kind: sdk.NotifyRequestsWaiting, OrgID: r.f.OrgID,
			Channel: "quiet", RequesterID: r.f.MemberID})
	}))
	priority := func(kind string) (n int) {
		require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT priority FROM river_job WHERE kind = 'notify.channel' AND args->'n'->>'Kind' = $1", kind).Scan(&n))
		return n
	}
	for _, kind := range []string{sdk.NotifyApproval, sdk.NotifyRequestsWaiting} {
		assert.Less(t, priority(sdk.NotifyBreakGlass), priority(kind), "River works the lower number first: %s", kind)
	}
}
