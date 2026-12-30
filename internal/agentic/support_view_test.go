package agentic_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestSupportHidesCommandText: in GetRun support reads neither the arguments of the tool
// calls nor a command of the run of somebody else; the mark text_hidden says that there
// was one. An admin of the customer reads all of it without a mark.
func TestSupportHidesCommandText(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	dbtest.Unchanged(t, pool, dbtest.NewFullTenant(t, pool, "b").ID)
	user, request := dbtest.NewSupport(t, pool, dbtest.Tenant{ID: f.OrgID, Name: "acme"})
	dbtest.GrantSupport(t, pool, request)
	support := principal.Principal{UserID: user, OrgID: f.OrgID, Role: principal.RoleAdmin, SupportRequestID: &request}
	const text = "mysql -pSECRET"
	agents := map[uuid.UUID]uuid.UUID{f.MemberID: dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude"), user: dbtest.Agent(t, pool, f.OrgID, user, "own")}
	run := func(sponsor uuid.UUID) string {
		return dbtest.AgentRun(t, pool, f.OrgID, agents[sponsor], 10, 4).String()
	}
	call := func(run, arguments string) {
		exec(t, sys, `INSERT INTO agent_tool_call (org_id, run_id, tool, arguments, traceparent, status) VALUES ($1, $2, 'ssh_exec', $3, '', 'running')`, f.OrgID, run, arguments)
	}
	fill := map[string]func(run string, sponsor uuid.UUID){
		"arguments": func(run string, _ uuid.UUID) { call(run, `{"command": "`+text+`"}`) },
		"session": func(run string, sponsor uuid.UUID) {
			exec(t, sys, "UPDATE session SET agent_run_id = $2, command = $3, classes = '{secrets}' WHERE id = $1", f.StartSession(t, pool, sponsor), run, text)
		},
		"approval": func(run string, sponsor uuid.UUID) {
			exec(t, sys, `INSERT INTO approval (org_id, kind, requester_user_id, agent_run_id, resource_id, command, status, expires_at)
				VALUES ($1, 'command', $2, $3, $4, $5, 'pending', now() + interval '5 minutes')`, f.OrgID, sponsor, run, f.ResourceID, text)
		},
		"denial": func(run string, _ uuid.UUID) {
			_, err := svc.RecordDenial(t.Context(), f.OrgID, uuid.MustParse(run), agentic.Denial{Resource: "web", Command: text, Classes: []string{"write"}})
			require.NoError(t, err)
		},
	}
	fill["all, twice, and last a denial without a command"] = func(run string, sponsor uuid.UUID) {
		for range 2 {
			for _, field := range []string{"arguments", "session", "approval", "denial"} {
				fill[field](run, sponsor)
			}
		}
		_, err := svc.RecordDenial(t.Context(), f.OrgID, uuid.MustParse(run), agentic.Denial{Resource: "web"})
		require.NoError(t, err)
	}
	h := agentic.NewHandler(svc, nil)
	read := func(p principal.Principal, run string) *werbotv1.GetRunResponse {
		t.Helper()
		res, err := h.GetRun(principal.With(t.Context(), p), req(&werbotv1.GetRunRequest{Id: run}))
		require.NoError(t, err)
		return res.Msg
	}
	admin := f.Principal(f.AdminID)
	for field, add := range fill {
		foreign, own := run(f.MemberID), run(user)
		add(foreign, f.MemberID)
		add(own, user)
		all, seen := read(admin, foreign), read(support, foreign)
		require.Contains(t, all.String(), text, "control: %s", field)
		assert.False(t, all.GetTextHidden(), field)
		assert.NotContains(t, seen.String(), "SECRET", field)
		all.TextHidden = true
		for _, c := range all.GetToolCalls() {
			clear(c.GetArguments().GetFields())
			assert.NotNil(t, seen.GetToolCalls()[0].Arguments, "empty and not missing")
		}
		for _, s := range all.GetSessions() {
			s.Command = ""
		}
		for _, a := range all.GetApprovals() {
			a.Command = ""
		}
		for _, d := range all.GetDenials() {
			d.Command = ""
		}
		assert.True(t, proto.Equal(all, seen), "%s: only the text is gone\nwant %v\ngot  %v", field, all, seen)

		// Support gets no agent; if it had one in this access, the text would be its own.
		assert.True(t, proto.Equal(read(admin, own), read(support, own)), "own: %s", field)
		assert.Contains(t, read(support, own).String(), text, "own: %s", field)
	}

	const address = "https://u:p@h.example.test:8443/p?token=x#f" //nolint:gosec // an invented address
	for sponsor, want := range map[uuid.UUID]string{f.MemberID: "https://h.example.test:8443", user: address} {
		denied := run(sponsor)
		_, err := svc.RecordDenial(t.Context(), f.OrgID, uuid.MustParse(denied), agentic.Denial{Resource: address})
		require.NoError(t, err)
		assert.Equal(t, address, read(admin, denied).GetDenials()[0].GetResource(), "control: an admin")
		seen := read(support, denied)
		assert.Equal(t, want, seen.GetDenials()[0].GetResource())
		assert.False(t, seen.GetTextHidden(), "a cut address has no mark")
	}

	empty := run(f.MemberID)
	call(empty, "{}")
	assert.False(t, read(support, empty).GetTextHidden(), "nothing was hidden")
}
