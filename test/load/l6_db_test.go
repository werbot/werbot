//go:build load

package load

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tcpv1 "github.com/werbot/werbot/gen/werbot/connector/tcp/v1"
	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/test/cluster"
)

// ruleWait bounds the wait for the L6 query rule on gw1: snapshot debounce
// and push (cluster.BindingPropagation) plus the parser warm-up.
const ruleWait = time.Minute

// l6DatabaseOverhead measures, per database, what alice's session through
// gw1's SSH entry adds to a direct session from this host: repeated and
// prepared operations, new texts, the stream and the connect, beside
// *l6Sessions background sessions per protocol at 20 operations a second.
// Alice has a query rule on the databases, so every operation is checked
// (no fast path) and a new text is fully parsed. RSS stays within budget
// (the gateway's with the parser allowance) in every sample.
func l6DatabaseOverhead(t *testing.T) {
	addQueryRule(t, st.SetupPhase3(t).Resources)
	waitQueryRule(t)
	ctx, stop := context.WithCancel(t.Context())
	var failed, done atomic.Int64
	var wg sync.WaitGroup
	for _, db := range l6DBs {
		background(ctx, t, db, &wg, &failed, &done)
	}
	t.Cleanup(func() { stop(); wg.Wait() }) // before the sessions close, also after a failed row
	samples := sampleEvery(ctx, t, st)
	for _, db := range l6DBs {
		dbRows(t, db)
	}
	stop()
	wg.Wait()
	all := <-samples
	report(t, "L6", fmt.Sprintf("background operations failed (%d sessions × 3 at 20/s)", *l6Sessions), "0",
		fmt.Sprintf("%d of %d", failed.Load(), done.Load()), failed.Load() == 0 && done.Load() > 0)
	reportRSS(t, "L6", all, "gw1", gwL6Budget)
	reportRSS(t, "L6", all, "gw2", gwL6Budget)
	reportRSS(t, "L6", all, "server1", serverBudget)
	reportRSS(t, "L6", all, "server2", serverBudget)
}

// dbRows measures one database: a direct session and one through gw1.
// The latency and connect rows go straight to gw1's SSH entry (dialGW1);
// the stream row goes through nginx (:2201) as werbot connect does.
func dbRows(t *testing.T, db l6DB) {
	ctx := t.Context()
	directDial := direct(net.JoinHostPort(db.ip, db.port))
	target := net.JoinHostPort(db.resource, db.port)
	gwDial := through(dialGW1(t, "alice+"+db.resource), target)
	if db.seed != nil {
		require.NoError(t, db.seed(ctx, directDial, "app", cluster.DBMarker), "store the %s stream value", db.resource)
	}
	d, v := openL6(t, db, directDial, "app", cluster.DBMarker), openL6(t, db, gwDial, db.user, "")
	for _, r := range []struct {
		row          string
		d, v         func(context.Context) error
		max50, max99 time.Duration
	}{
		{"repeated", d.repeated, v.repeated, repeatP50, repeatP99},
		{"prepared", d.prepared, v.prepared, repeatP50, repeatP99},
		{"new text", d.newText, v.newText, 0, newTextP99},
	} {
		if r.d == nil {
			continue
		}
		name := db.resource + " " + r.row
		p50, p99, k := overhead(t, timed(t, name+" direct", r.d), timed(t, name+" through Werbot", r.v), *l6Samples, r.max50, r.max99)
		criterion, result := "p99 ≤ "+ms(r.max99), "p99 "+ms(p99)
		if r.max50 > 0 {
			criterion, result = fmt.Sprintf("≤ %s / %s", ms(r.max50), ms(r.max99)), fmt.Sprintf("%s / %s", ms(p50), ms(p99))
		}
		result += ", " + attemptOf(k)
		report(t, "L6", name+" added p50 / p99", criterion, result, (r.max50 == 0 || p50 <= r.max50) && p99 <= r.max99)
	}
	streamRow(t, db, d, openL6(t, db, through(st.Dial(t, nginxAddr(2201), "alice+"+db.resource), target), db.user, ""))
	connectRow(t, db.resource+" connect added p99", connectP99,
		func(ctx context.Context) error { return db.connect(ctx, directDial, "app", cluster.DBMarker) },
		func(ctx context.Context) error { return db.connect(ctx, gwDial, db.user, "") })
}

// streamRow reports Werbot's stream throughput against its reference:
// direct, or a "tcp" resource to the same target in the same run
// (db.tcpHost, tcpRef). Every row prints direct, tcp when used, and Werbot
// in MB/s.
func streamRow(t *testing.T, db l6DB, d, v *l6Conn) {
	names, ops := []string{"direct"}, []func() time.Duration{timed(t, db.resource+" stream direct", d.stream)}
	if db.tcpHost != "" {
		r := tcpRef(t, db)
		names, ops = append(names, "tcp"), append(ops, timed(t, db.resource+" stream through a tcp resource", r.stream))
	}
	names, ops = append(names, "Werbot"), append(ops, timed(t, db.resource+" stream through Werbot", v.stream))
	med, k := throughput(t, ops...)
	rates := make([]string, len(med))
	for i, m := range med {
		rates[i] = fmt.Sprintf("%s %.0f MB/s", names[i], db.streamBytes/1e6/m.Seconds())
	}
	sh := refShare(med)
	report(t, "L6", fmt.Sprintf("%s stream (Werbot / %s)", db.resource, names[len(names)-2]), fmt.Sprintf("≥ %.0f %%", 100*streamShare),
		fmt.Sprintf("%.1f %% (%s), %s", 100*sh, strings.Join(rates, ", "), attemptOf(k)), sh >= streamShare)
}

// tcpRef opens a session of db through a "tcp" resource of the pool to
// db.tcpHost at db.port, reached as the stream row's Werbot session is
// (nginx :2201, gw1, a direct-tcpip channel), with the primary account: the
// tcp connector copies each way, so Werbot / tcp is what the database
// connector adds over the SSH transport. It waits for the resource to reach
// gw1; Cleanup closes the session and deletes the resource.
func tcpRef(t *testing.T, db l6DB) *l6Conn {
	t.Helper()
	name := db.resource + "-tcp"
	port, err := strconv.ParseUint(db.port, 10, 16)
	require.NoError(t, err)
	st.AddPortResource(t, name, &tcpv1.Config{Host: db.tcpHost, Ports: []*connectorv1.PortRange{{Port: uint32(port)}}})
	dial := through(st.Dial(t, nginxAddr(2201), "alice+"+name), net.JoinHostPort(name, db.port))
	var c atomic.Pointer[l6Conn] // Eventually runs the condition in its own goroutine
	opened := func() bool {
		r, err := db.open(t.Context(), dial, "app", cluster.DBMarker)
		c.Store(r)
		return err == nil
	}
	require.Eventually(t, opened, cluster.BindingPropagation, 100*time.Millisecond, "%s reaches gw1", name)
	t.Cleanup(c.Load().close)
	return c.Load()
}

// connectRow reports the added connect p99 of proxied over direct, l6Connects of each per attempt.
func connectRow(t *testing.T, row string, budget time.Duration, direct, proxied func(context.Context) error) {
	_, p99, k := overhead(t, timed(t, row+" (direct)", direct), timed(t, row+" (Werbot)", proxied), l6Connects, 0, budget)
	report(t, "L6", row, "≤ "+ms(budget), ms(p99)+", "+attemptOf(k), p99 <= budget)
}

// openL6 opens a session of db; Cleanup closes it.
func openL6(t *testing.T, db l6DB, dial dialer, user, pass string) *l6Conn {
	t.Helper()
	c, err := db.open(t.Context(), dial, user, pass)
	require.NoError(t, err, "open a %s session", db.resource)
	t.Cleanup(c.close)
	return c
}

// background opens *l6Sessions sessions of db through gw1, each over its
// own SSH connection, and runs the repeated operation on each every
// l6OpsEvery until ctx ends; done and failed count the operations.
func background(ctx context.Context, t *testing.T, db l6DB, wg *sync.WaitGroup, failed, done *atomic.Int64) {
	t.Helper()
	target := net.JoinHostPort(db.resource, db.port)
	for range *l6Sessions {
		c := openL6(t, db, through(st.Dial(t, nginxAddr(2201), "alice+"+db.resource), target), db.user, "")
		wg.Go(func() {
			tick := time.NewTicker(l6OpsEvery)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				if err := c.repeated(ctx); err != nil && ctx.Err() == nil {
					failed.Add(1)
				}
				done.Add(1)
			}
		})
	}
}

// addQueryRule denies alice destructive operations on the three databases:
// a query rule for her, so the gateway checks each of her operations.
// Cleanup deletes it: the other subtests measure without it.
func addQueryRule(t *testing.T, ids map[string]uuid.UUID) {
	t.Helper()
	dbs := make([]string, 0, len(l6DBs))
	for _, db := range l6DBs {
		dbs = append(dbs, ids[db.resource].String())
	}
	res, err := st.Edge.Policy.CreateCommandRule(t.Context(), connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: "l6-query-rule", Subjects: &werbotv1.Subjects{Users: []string{st.AliceID.String()}}, Classes: []string{"destructive"},
		Effect: "deny", Message: "L6: every operation is checked", ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: dbs},
	}))
	require.NoError(t, err, "L6 query rule")
	t.Cleanup(func() {
		_, err := st.Edge.Policy.DeleteCommandRule(context.Background(), connect.NewRequest(&werbotv1.DeleteCommandRuleRequest{Id: res.Msg.GetRule().GetId()}))
		assert.NoError(t, err, "delete the L6 query rule")
	})
}

// waitQueryRule waits until gw1 refuses alice a destructive statement on
// prod-db (42501 with the werbot: prefix): the rule is in gw1's snapshot and
// the parser classifies. Each try is a new session; the statement drops
// nothing when it does run (no such table).
func waitQueryRule(t *testing.T) {
	t.Helper()
	c := st.Dial(t, nginxAddr(2201), "alice+prod-db")
	var last error
	deadline := time.Now().Add(ruleWait)
	for time.Now().Before(deadline) {
		last = destructiveRefused(t.Context(), through(c, "prod-db:5432"))
		if last == nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the L6 query rule is not enforced on gw1 within %s: %v", ruleWait, last)
}

// destructiveRefused is nil when a destructive statement of a new prod-db session is refused by the gateway.
func destructiveRefused(ctx context.Context, dial dialer) error {
	c, err := dialPG(ctx, dial, "alice", "")
	if err != nil {
		return err
	}
	defer func() { _ = c.Close(context.Background()) }()
	_, err = c.Exec(ctx, "DROP TABLE IF EXISTS l6_absent").ReadAll()
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == "42501" && strings.HasPrefix(pe.Message, "werbot: ") {
		return nil
	}
	return fmt.Errorf("not refused by the gateway: %v", err)
}
