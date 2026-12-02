//go:build load

package load

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

const (
	// baoToken is the dev-mode root token of openbao (-dev-root-token-id in test/targets/phase3.yaml).
	baoToken = "root"
	// remoteRunCalls are the tool calls one remote run (one MCP token, one
	// client session) makes here. /mcp counts every POST of a client
	// session, initialize and notifications/initialized included, against
	// 600 a minute (mcpremote defaultRate, fixed windows): 2 + 590 stay
	// within it in any window, and below agentic.MaxToolCallsPerRun and the
	// default max_queries (1000 each).
	remoteRunCalls = 590
	remoteWarm     = 50 // calls that warm a new run's prod-db session, not measured
)

// selectOne is the db_query of the remote runs and of the direct session.
var selectOne = map[string]any{"resource": "prod-db", "query": "SELECT 1"}

// l6VaultConnect: with OpenBao answering a kv get within vaultP99 (else the
// stand is too slow and the test skips: a skip is not a pass), a connect to
// vault-db through gw1 (password fetched from OpenBao) adds at most
// connectP99 over the database's own handshake: a direct connect to the
// same target as the same role vault_app.
func l6VaultConnect(t *testing.T) {
	st.SetupPhase3(t)
	bao := "http://" + st.Addr(t, "openbao", 8200)
	get := timed(t, "OpenBao kv get", func(ctx context.Context) error { return baoGet(ctx, bao) })
	for range l6Warmup {
		get()
	}
	kv := make([]time.Duration, 0, l6Connects)
	for range l6Connects {
		kv = append(kv, get())
	}
	pre := p99(kv)
	fmt.Println(resultLine("L6", "OpenBao kv get p99 (precondition)", "≤ "+ms(vaultP99), ms(pre), pre <= vaultP99))
	if pre > vaultP99 {
		t.Skipf("precondition: OpenBao answers in %s p99, over %s: the stand is slow, not Werbot", ms(pre), ms(vaultP99))
	}
	pg := l6DBs[0] // vault-db is the PostgreSQL target as vault_app
	target := direct(net.JoinHostPort(pg.ip, pg.port))
	vault := through(st.Dial(t, nginxAddr(2201), "alice+vault-db"), "vault-db:5432")
	requireVaultApp(t, vault)
	connectRow(t, "vault-db connect added p99 (over direct)", connectP99,
		func(ctx context.Context) error { return connectPG(ctx, target, "vault_app", cluster.VaultMarker) },
		func(ctx context.Context) error { return connectPG(ctx, vault, "alice", "") })
}

// baoGet reads the vault-db secret as root; the body (a marker) is never shown.
func baoGet(ctx context.Context, bao string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bao+"/v1/secret/data/werbot/db", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", baoToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

// requireVaultApp requires a vault-db session to log in as vault_app, the
// role whose password only OpenBao holds: the connects measure the fetch.
func requireVaultApp(t *testing.T, dial dialer) {
	t.Helper()
	c, err := dialPG(t.Context(), dial, "alice", "")
	require.NoError(t, err, "connect to vault-db")
	defer func() { _ = c.Close(context.Background()) }()
	res, err := c.Exec(t.Context(), "SELECT current_user").ReadAll()
	require.NoError(t, err)
	require.True(t, len(res) == 1 && len(res[0].Rows) == 1, "one row of current_user")
	require.Equal(t, "vault_app", string(res[0].Rows[0][0]), "vault-db logs in with the password from OpenBao")
}

// l6RemoteDBQueryWarm: a remote MCP client through nginx (/mcp by
// Authorization, one replica per token) repeats db_query "SELECT 1" on
// prod-db in a warm run; a call adds at most remoteP99 over the same query
// on a direct session.
func l6RemoteDBQueryWarm(t *testing.T) {
	st.SetupPhase3(t)
	pg := l6DBs[0]
	d := openL6(t, pg, direct(net.JoinHostPort(pg.ip, pg.port)), "app", cluster.DBMarker)
	w := &warmRuns{t: t}
	_, p99, k := overhead(t, timed(t, "SELECT 1 direct", d.repeated), w.call, *l6Samples, 0, remoteP99)
	report(t, "L6", "remote db_query added p99 (warm run, nginx affinity)", "≤ "+ms(remoteP99), ms(p99)+", "+attemptOf(k), p99 <= remoteP99)
}

// warmRuns is the remote agent of RemoteDBQueryWarm. A run takes at most
// remoteRunCalls calls, so it starts a new run (a new MCP token and
// client) when one is used up and warms its prod-db session with remoteWarm
// calls before measuring any.
type warmRuns struct {
	t     *testing.T
	r     *p3stand.RemoteMCP
	calls int
}

// call times one db_query of a warm run, which must answer ok.
func (w *warmRuns) call() time.Duration {
	if w.r == nil || w.calls >= remoteRunCalls {
		w.next()
	}
	return w.query()
}

func (w *warmRuns) next() {
	if w.r != nil {
		_ = w.r.Close() // the run lasts; its client is done
	}
	w.r, w.calls = st.RemoteAgent(w.t), 0
	for range remoteWarm {
		w.query()
	}
}

func (w *warmRuns) query() time.Duration {
	w.calls++
	t0 := time.Now()
	res, err := w.r.Call(w.t.Context(), "db_query", selectOne)
	took := time.Since(t0)
	require.NoError(w.t, err, "db_query")
	if !queryOK(res) {
		w.t.Fatalf("db_query did not answer ok: %s", cluster.ToolText(res))
	}
	return took
}

// queryOK reports whether res is a db_query result with status ok.
func queryOK(res *mcp.CallToolResult) bool {
	if res.IsError {
		return false
	}
	raw, err := json.Marshal(res.StructuredContent)
	var out dbquery.Result
	return err == nil && json.Unmarshal(raw, &out) == nil && out.Status == "ok"
}
