//go:build cluster

package cluster

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"regexp"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// Refusal texts of a query under an approval rule (13 §4.5, docs/databases.md).
var (
	waitingNotice = regexp.MustCompile(`^werbot: Waiting for approval ([0-9a-f-]{36}), timeout \S+: \S+$`)
	rerunError    = regexp.MustCompile(`^werbot: approval required ([0-9a-f-]{36}): \S+; rerun after approval$`)
)

// TestQueryApprovalAcrossReplicas (13 §4.5, K3 26.4): a person's write
// under an approval rule is decided on the replica without the tunnel of
// the gateway that asked. PostgreSQL holds the query on gw1 and runs it
// within ApprovalPropagation of the approval; MySQL refuses at once and
// the same text, rerun through gw2, runs within ApprovalPropagation.
func TestQueryApprovalAcrossReplicas(t *testing.T) {
	st.Healthy(t)
	p := st.SetupPhase3(t)
	bob := approverOn(t, st.B) // server2; gw1's tunnel is on server1
	queryRule(t, p.Resources[prodDB], p.Resources[prodMySQL])

	t.Run("postgres waits", func(t *testing.T) { postgresWaits(t, p, bob) })
	t.Run("mysql reruns", func(t *testing.T) { mysqlReruns(t, p, bob) })
}

// postgresWaits: the gateway holds a person's write on gw1 with a notice
// naming the approval; bob's approval on server2 runs it within
// ApprovalPropagation.
func postgresWaits(t *testing.T, p *Phase3, bob API) {
	t.Helper()
	notices := make(chan string, 1) // the first notice; the reminders every 30 s are dropped
	conn := pgOver(t, st.Dial(t, st.Addr(t, "nginx", 2201), "alice+"+prodDB), prodDB, func(n *pgconn.Notice) {
		select {
		case notices <- n.Message:
		default:
		}
	})
	var qty int
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT qty FROM orders WHERE id = 1").Scan(&qty), "a person reads %s", prodDB)
	done := make(chan error, 1)
	go func() {
		tag, err := conn.Exec(context.Background(), updateFirst)
		if err == nil && tag.RowsAffected() != 1 {
			err = errors.New(tag.String())
		}
		done <- err
	}()
	var id string
	select {
	case n := <-notices:
		m := waitingNotice.FindStringSubmatch(n)
		require.NotNil(t, m, "the gateway's notice: %q", n)
		id = m[1]
	case err := <-done:
		t.Fatalf("the write answered before any approval: %v", err)
	case <-time.After(approvalAppears):
		t.Fatalf("no approval notice within %s", approvalAppears)
	}
	assert.Equal(t, [3]string{"command", "pending", "gw1"}, approvalOf(t, id, p.Resources[prodDB]), "the request waits on gw1")

	t0 := time.Now()
	_, err := bob.AccessRequests.Approve(t.Context(), connect.NewRequest(&werbotv1.ApproveRequest{Id: id}))
	require.NoError(t, err)
	select {
	case err := <-done:
		require.NoError(t, err, "the held write")
		t.Logf("held write ran %s after the approval", time.Since(t0))
	case <-time.After(ApprovalPropagation):
		t.Fatalf("the write still waits %s after the approval on the other replica", ApprovalPropagation)
	}
	var after int
	require.NoError(t, conn.QueryRow(t.Context(), "SELECT qty FROM orders WHERE id = 1").Scan(&after))
	assert.Equal(t, qty+1, after, "the approved write ran once")
}

// mysqlReruns: a person's write is refused through gw1 with the approval to
// ask for; after bob's approval on server2 the same text runs through gw2
// within ApprovalPropagation.
func mysqlReruns(t *testing.T, p *Phase3, bob API) {
	t.Helper()
	gw1 := mysqlOver(t, st.Dial(t, st.Addr(t, "nginx", 2201), "alice+"+prodMySQL), prodMySQL)
	gw2 := mysqlOver(t, st.Dial(t, st.Addr(t, "nginx", 2202), "alice+"+prodMySQL), prodMySQL)
	var qty int
	for _, db := range []*sql.DB{gw1, gw2} {
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT qty FROM orders WHERE id = 1").Scan(&qty), "a person reads %s", prodMySQL)
	}
	_, err := gw1.ExecContext(t.Context(), updateFirst)
	me, ok := errors.AsType[*mysql.MySQLError](err)
	require.True(t, ok, "a MySQL refusal, got %v", err)
	assert.Equal(t, [2]any{uint16(1227), "42000"}, [2]any{me.Number, string(me.SQLState[:])})
	m := rerunError.FindStringSubmatch(me.Message)
	require.NotNil(t, m, "the gateway's refusal: %q", me.Message)
	got := approvalOf(t, m[1], p.Resources[prodMySQL])
	assert.Equal(t, [2]string{"command", "pending"}, [2]string{got[0], got[1]}, "a request of the refused text")

	t0 := time.Now()
	_, err = bob.AccessRequests.Approve(t.Context(), connect.NewRequest(&werbotv1.ApproveRequest{Id: m[1]}))
	require.NoError(t, err)
	res, err := gw2.ExecContext(t.Context(), updateFirst)
	require.NoError(t, err, "the rerun through gw2")
	require.LessOrEqual(t, time.Since(t0), ApprovalPropagation, "the rerun reuses the approval")
	n, err := res.RowsAffected()
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Equal(t, [3]string{"command", "approved", "gw2"}, approvalOf(t, m[1], p.Resources[prodMySQL]),
		"the rerun through gw2 reused the approval and moved it there")
	var after int
	require.NoError(t, gw2.QueryRowContext(t.Context(), "SELECT qty FROM orders WHERE id = 1").Scan(&after))
	assert.Equal(t, qty+1, after, "the approved write ran once")
}

// bobSession is bob's session cookie once approverOn added him: the stand
// keeps its members from one scenario to the next.
var bobSession string

// approverOn returns the API of bob, an admin it adds to the stand once, on
// the replica of api (the session cookie works on every replica): a person
// never decides the approval of their own query, nor a sponsor that of
// their agent while another member may (access canDecide).
func approverOn(t *testing.T, api API) API {
	t.Helper()
	if bobSession == "" {
		bob := st.AddMember(t, "bob@example.com", werbotv1.Role_ROLE_ADMIN)
		u, err := url.Parse(bob.BaseURL)
		require.NoError(t, err)
		for _, c := range bob.HTTP.Jar.Cookies(u) {
			if c.Name == sessionCookie {
				bobSession = c.Value
			}
		}
		require.NotEmpty(t, bobSession, "no session of bob")
	}
	return st.NewAPI(api.BaseURL, bobSession)
}

// queryRule makes a person's write on resources wait for an approval and
// waits until both gateways hold it; Cleanup deletes it.
func queryRule(t *testing.T, resources ...uuid.UUID) {
	t.Helper()
	ids := make([]string, 0, len(resources))
	for _, id := range resources {
		ids = append(ids, id.String())
	}
	res, err := st.Edge.Policy.CreateCommandRule(t.Context(), connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: "cluster-people-write", Subjects: &werbotv1.Subjects{AllUsers: true}, Classes: []string{"write"}, Effect: "approval",
		Message: "write to prod needs approval", ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: ids},
	}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := st.Edge.Policy.DeleteCommandRule(context.Background(), connect.NewRequest(&werbotv1.DeleteCommandRuleRequest{Id: res.Msg.GetRule().GetId()}))
		assert.NoError(t, err, "delete the query rule")
	})
	awaitSnapshot(t)
}

// approvalOf is the kind, status and waiting gateway instance of approval
// id, which must be a request on resource.
func approvalOf(t *testing.T, id string, resource uuid.UUID) [3]string {
	t.Helper()
	var out [3]string
	var on uuid.UUID
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT a.kind, a.status, coalesce(gi.hostname, ''), a.resource_id
		FROM approval a LEFT JOIN gateway_instance gi ON gi.id = a.gateway_instance_id WHERE a.id = $1`, id).
		Scan(&out[0], &out[1], &out[2], &on), "approval %s", id)
	require.Equal(t, resource, on, "resource of approval %s", id)
	return out
}

// mysqlOver opens a go-sql-driver pool of one connection to the app database
// of resource over direct-tcpip channels of c, as alice (the gateway takes
// any user and no password); Cleanup closes it.
func mysqlOver(t *testing.T, c *gossh.Client, resource string) *sql.DB {
	t.Helper()
	target := net.JoinHostPort(resource, "3306")
	cfg := mysql.NewConfig()
	cfg.User, cfg.Net, cfg.Addr, cfg.DBName = "alice", "tcp", target, "app"
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", target) }
	cn, err := mysql.NewConnector(cfg)
	require.NoError(t, err)
	db := sql.OpenDB(cn)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}
