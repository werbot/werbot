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
	url := "https://werbot.test/agents/runs/" + run.String()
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
