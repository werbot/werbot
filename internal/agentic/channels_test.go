package agentic_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// fakeChannels records the channel events it is given, or fails them all.
type fakeChannels struct {
	evs  []agentic.ChannelEvent
	fail bool
}

func (c *fakeChannels) EnqueueTx(_ context.Context, _ pgx.Tx, ev agentic.ChannelEvent) error {
	if c.fail {
		return errors.New("queue down")
	}
	c.evs = append(c.evs, ev)
	return nil
}

// TestAgentDangerousEvent: a denial with a destructive or secrets class tells
// the channels (sponsor, owner, admin) without the command, in the denial's
// transaction; other classes tell them nothing.
func TestAgentDangerousEvent(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	mails, ch := &dbtest.Mails{}, &fakeChannels{}
	svc := agentic.New(pool, mails, agentic.Config{WebURL: "https://werbot.test", Channels: ch})
	f := dbtest.Seed(t, pool)
	run := dbtest.AgentRun(t, pool, f.OrgID, dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude"), 10, 4)
	deny := func(cmd string, classes ...string) {
		t.Helper()
		_, err := svc.RecordDenial(bg, f.OrgID, run, agentic.Denial{Resource: "web", Command: cmd, Classes: classes})
		require.NoError(t, err)
	}

	deny("command-marker-1", "destructive")
	deny("command-marker-2", "read", "secrets")
	url := "https://werbot.test/activity/agents/runs/" + run.String()
	want := func(classes string) agentic.ChannelEvent {
		return agentic.ChannelEvent{Kind: sdk.NotifyAgentDangerous, OrgID: f.OrgID, Title: "Agent denied",
			Text: "claude was denied on web [" + classes + "]", URL: url}
	}
	require.Len(t, ch.evs, 2, "positive control: one event per dangerous denial")
	for i, classes := range []string{"destructive", "read, secrets"} {
		ev := ch.evs[i]
		assert.ElementsMatch(t, []uuid.UUID{f.MemberID, f.OwnerID, f.AdminID}, ev.Recipients)
		ev.Recipients = nil
		assert.Equal(t, want(classes), ev)
		assert.NotContains(t, fmt.Sprintf("%+v", ch.evs[i]), "command-marker")
	}
	assert.Len(t, mails.To("agent_alert"), 3, "the secrets denial mails as before")

	ch.evs = nil
	deny("id", "read")
	deny("curl https://x.test", "egress")
	assert.Empty(t, ch.evs, "no event for read or egress")

	ch.fail = true
	_, err := svc.RecordDenial(bg, f.OrgID, run, agentic.Denial{Resource: "web", Command: "id", Classes: []string{"destructive"}})
	require.Error(t, err)
	assert.Equal(t, runState{Status: "running", DenialsInRow: 4}, stateOf(t, sys, run), "the event is part of the denial's transaction")
}

// TestSupportNotARecipient: a denied command tells the owners and admins of the
// customer by mail and channel, never a temporary member of support, as sponsor of
// the agent neither. Organization B is told nothing.
func TestSupportNotARecipient(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	mails, ch := &dbtest.Mails{}, &fakeChannels{}
	svc := agentic.New(pool, mails, agentic.Config{WebURL: "https://werbot.test", Channels: ch})
	f := dbtest.Seed(t, pool)
	dbtest.Unchanged(t, pool, dbtest.NewFullTenant(t, pool, "b").ID)
	support, request := dbtest.NewSupport(t, pool, dbtest.Tenant{ID: f.OrgID, Name: "a"})
	dbtest.GrantSupport(t, pool, request)
	for name, sponsor := range map[string]uuid.UUID{"the member": f.MemberID, "support": support} {
		mails.Reset()
		ch.evs = nil
		want, users := []string{}, []uuid.UUID{f.OwnerID, f.AdminID}
		if sponsor != support {
			users = append(users, sponsor)
		}
		for _, u := range users {
			want = append(want, userField(t, sys, "email", u))
		}
		run := dbtest.AgentRun(t, pool, f.OrgID, dbtest.Agent(t, pool, f.OrgID, sponsor, "claude"), 10, 4)
		_, err := svc.RecordDenial(bg, f.OrgID, run, agentic.Denial{Resource: "web", Command: "cat id_rsa", Classes: []string{"secrets"}})
		require.NoError(t, err)
		assert.ElementsMatch(t, want, mails.To("agent_alert"), "sponsor: %s", name)
		require.Len(t, ch.evs, 1)
		assert.ElementsMatch(t, users, ch.evs[0].Recipients, "sponsor: %s", name)
	}
}

// TestSupportSponsorHasNoRun: the client session of a person of support gets no run, not
// a new one nor a live one. After the end of the access there is still no new one, and
// the live one carries no role. A member has both.
func TestSupportSponsorHasNoRun(t *testing.T) {
	svc, pool, f := newTestService(t)
	support, request := dbtest.NewSupport(t, pool, dbtest.Tenant{ID: f.OrgID, Name: "a"})
	dbtest.GrantSupport(t, pool, request)
	sys := dbtest.SystemPool(t, pool)
	sessions := func(user uuid.UUID) (idle, live uuid.UUID) {
		agent := dbtest.Agent(t, pool, f.OrgID, user, "claude")
		idle, live = f.MCPSession(t, pool, user, agent), f.MCPSession(t, pool, user, agent)
		exec(t, sys, "UPDATE agent_run SET cli_session_id = $1 WHERE id = $2", live, dbtest.AgentRun(t, pool, f.OrgID, agent, 100, 4))
		return idle, live
	}
	idle, live := sessions(f.AdminID)
	for _, session := range []uuid.UUID{idle, live} {
		_, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
		require.NoError(t, err)
	}
	idle, live = sessions(support)
	refused := func(session uuid.UUID) {
		t.Helper()
		_, err := svc.RunForSession(bg, f.OrgID, session, "claude-code")
		require.ErrorContains(t, err, "agents are not allowed for support access")
	}
	refused(idle)
	refused(live)
	exec(t, sys, "UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", support)
	refused(idle)
	run, err := svc.RunForSession(bg, f.OrgID, live, "claude-code")
	require.NoError(t, err)
	assert.Empty(t, run.SponsorRole)
}
