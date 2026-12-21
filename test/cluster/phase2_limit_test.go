//go:build cluster

package cluster

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/clientauth"
)

const (
	maxActions = 10              // #19: max_actions of the run; twice as many calls
	raceWindow = 5 * time.Second // the calls reach both servers; a gateway gives the start of a session 10 s
)

// TestScenario19AgentActionLimitAcrossReplicas: 20 calls of one run with
// max_actions = 10, half of them through each gateway and its replica;
// Postgres counts them, so exactly 10 run and the others get Agent limit
// exceeded (12 §12 #19, Ruling G17). werbot mcp keeps one connection per
// resource, so the test dials gw1 and gw2 itself with the run's certificate.
func TestScenario19AgentActionLimitAcrossReplicas(t *testing.T) {
	st.Healthy(t)
	ctx := context.Background()
	home := cliHome(t, st.Edge, st.Edge.BaseURL)
	created, err := st.Edge.Agents.CreateAgent(ctx, connect.NewRequest(&werbotv1.CreateAgentRequest{
		Name: "limits", Limits: &werbotv1.AgentLimits{MaxActions: maxActions, MaxConcurrent: 32},
	}))
	require.NoError(t, err)
	t.Cleanup(func() { // after the run ends: a rerun on a kept stand creates the agent again
		_, err := st.Edge.Agents.DeleteAgent(context.Background(), connect.NewRequest(&werbotv1.DeleteAgentRequest{Id: created.Msg.GetAgent().GetId()}))
		assert.NoError(t, err, "delete agent limits")
	})
	runID, conns := dialRun(t, home, "limits")

	res := make([]struct {
		out  string
		code int
		err  error
	}, 2*maxActions)
	call := func(i int) { res[i].out, res[i].code, res[i].err = run(conns[i%2], "id") }
	call(0) // the first call of each side runs before the race, so both instances
	call(1) // have a session of the run whichever side wins the actions left
	var wg sync.WaitGroup
	raceForRun(t, runID, (len(res)-len(conns))/len(conns), func() {
		for i := len(conns); i < len(res); i++ {
			wg.Go(func() { call(i) })
		}
	})
	wg.Wait()
	var ok, limited int
	for i, r := range res {
		switch {
		case r.err != nil:
			t.Errorf("call %d: %v", i, r.err)
		case r.code == 0 && strings.HasPrefix(r.out, "uid="):
			ok++
		case r.code == 1 && r.out == "Agent limit exceeded\r\n":
			limited++
		default:
			t.Errorf("unexpected answer of call %d: exit %d, output %q", i, r.code, r.out)
		}
	}
	assert.Equal(t, maxActions, ok, "calls that ran")
	assert.Equal(t, maxActions, limited, "calls refused with Agent limit exceeded")

	var actions, sessions, instances int
	require.NoError(t, st.DB.QueryRow(ctx, `SELECT r.actions, count(s.id), count(DISTINCT s.gateway_instance_id)
		FROM agent_run r LEFT JOIN session s ON s.agent_run_id = r.id WHERE r.id = $1 GROUP BY r.actions`, runID).
		Scan(&actions, &sessions, &instances))
	assert.Equal(t, maxActions, actions, "agent_run.actions")
	assert.Equal(t, maxActions, sessions, "sessions of the run")
	if instances != 2 {
		t.Fatalf("sessions of the run landed on %d gateway instance(s), want 2: the limit was not tested across replicas", instances)
	}
}

// dialRun starts a run of agent from the CLI profile in home and connects to
// target as that run through gw1 and through gw2; Cleanup closes both
// connections and ends the run.
func dialRun(t *testing.T, home, agent string) (id uuid.UUID, conns [2]*gossh.Client) {
	t.Helper()
	p, err := clientauth.Current(home, func(string) string { return "" })
	require.NoError(t, err)
	r, err := p.ExchangeAgent(t.Context(), agent, agentClient, "cluster")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, r.End(context.Background()), "end of the run") })
	signer, err := r.Signer(t.Context())
	require.NoError(t, err)
	cfg := st.clientConfig("alice+target", gossh.FixedHostKey(st.HostKey))
	cfg.Auth = []gossh.AuthMethod{gossh.PublicKeys(signer)}
	for i, port := range []int{2201, 2202} {
		c, err := gossh.Dial("tcp", st.Addr(t, "nginx", port), cfg)
		require.NoError(t, err, "the run on nginx :%d", port)
		t.Cleanup(func() { _ = c.Close() })
		conns[i] = c
	}
	return r.RunID, conns
}

// raceForRun holds the row of run runID, which the start of each of its sessions
// locks to count the action, calls start and lets the row go once perServer
// session starts wait for it on each server replica: they compete for the
// actions left all at once. It relies on the row lock of the session start
// (ActionGate of internal/agentic): if the product counts another way, this
// helper has to change.
func raceForRun(t *testing.T, runID uuid.UUID, perServer int, start func()) {
	t.Helper()
	ctx := context.Background()
	tx, err := st.DB.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SELECT FROM agent_run WHERE id = $1 FOR UPDATE", runID)
	require.NoError(t, err)
	start()
	want := [2]int{perServer, perServer}
	require.NoError(t, poll(ctx, raceWindow, func(ctx context.Context) error {
		var got [2]int
		err := st.DB.QueryRow(ctx, `SELECT count(*) FILTER (WHERE client_addr = $1::text::inet), count(*) FILTER (WHERE client_addr = $2::text::inet)
			FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '-- name: ActionGate %'`, IPServer1, IPServer2).Scan(&got[0], &got[1])
		if err == nil && got != want {
			err = fmt.Errorf("session starts that wait on server1 and server2: %v, want %v", got, want)
		}
		return err
	}), "the calls of the run do not meet")
}
