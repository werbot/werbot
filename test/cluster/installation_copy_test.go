//go:build cluster

package cluster

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/anypb"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// quiet is how long the copy has for an attempt: exports are due every 5 s, mail at once.
const quiet = 45 * time.Second

// ahead is far more transactions than the stand or a restore makes. An export reads in the
// order of their numbers, and a new cluster counts from the start again: the counter of the
// installation goes this far before the sink is created, so that of the copy is below.
const ahead = 20000

// dbCopy is the server `copy` on a dump of the stand's database. It has the environment of
// the others, but on its network every name outside is the trap.
type dbCopy struct {
	api  API
	host string
	sink p3stand.Receiver // takes the place of the installation's
	old  []uuid.UUID      // the events that wait for the sink in the dump, in order
}

// startCopy restores a dump into an empty cluster and starts the server on it, with jobs
// that waited when the dump was made. The new cluster has made n transactions more. sink is
// the address of the installation's audit sink.
func startCopy(t *testing.T, n int, sink *url.URL, secret string) *dbCopy {
	t.Helper()
	ctx := context.Background()
	c := &dbCopy{}
	t.Cleanup(func() {
		_, err := st.Compose(context.Background(), "rm", "-sfv", "copy", "copydb", "trap")
		assert.NoError(t, err)
	})
	_, err := st.Compose(ctx, "up", "-d", "--wait", "copydb", "trap")
	require.NoError(t, err)
	dump, err := st.ComposeIn(ctx, "", "exec", "-T", "postgres", "pg_dump", "-U", "werbot", "-Fc", "werbot")
	require.NoError(t, err)
	roles, err := st.ComposeIn(ctx, "", "run", "--rm", "--no-deps", "-T", "operator", "migrate", "--print-roles-sql")
	require.NoError(t, err)
	psql(t, "copydb", roles)
	_, err = st.ComposeIn(ctx, dump, "exec", "-T", "copydb", "pg_restore", "-U", "werbot", "-d", "werbot", "--exit-on-error")
	require.NoError(t, err)
	psql(t, "copydb", `UPDATE session SET started_at = started_at - interval '400 days', ended_at = ended_at - interval '400 days' WHERE ended_at IS NOT NULL;
UPDATE org_setting SET recording_retention = '1 day';
UPDATE audit_sink SET enabled = true;
INSERT INTO river_job (kind, queue, args, max_attempts) VALUES ('recording.retention', 'recordings', '{}', 1);`)
	transactions(t, "copydb", n)
	c.old = c.events(t, "(e.xid, e.id) > (s.cursor_xid, s.cursor_id)")
	c.sink.SetSecret(secret)
	cfg, err := p3stand.ServerTLS(CertDir, p3stand.FakeHost)
	require.NoError(t, err)
	ln, err := tls.Listen("tcp", net.JoinHostPort("10.231.2.1", sink.Port()), cfg) // of the network of the copy
	require.NoError(t, err)
	srv := &http.Server{Handler: &c.sink, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	_, err = st.Compose(ctx, "up", "-d", "copy")
	require.NoError(t, err)
	id, err := st.Compose(ctx, "ps", "-q", "copy")
	require.NoError(t, err)
	ip, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", strings.TrimSpace(id)).Output() //nolint:gosec // container id from compose
	require.NoError(t, err)
	c.host = strings.TrimSpace(string(ip)) // an internal network publishes no port: only this host reaches it
	edge, err := url.Parse(st.Edge.BaseURL)
	require.NoError(t, err)
	c.api = st.NewAPI("http://"+net.JoinHostPort(c.host, "8080"), st.Edge.HTTP.Jar.Cookies(edge)[0].Value)
	c.ready(t)
	return c
}

func (c *dbCopy) ready(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return Ready(net.JoinHostPort(c.host, "8080")) == http.StatusOK }, time.Minute, 500*time.Millisecond)
}

// events are those that the sink s takes and that fulfil where, in the order they were written.
func (*dbCopy) events(t *testing.T, where string) []uuid.UUID {
	t.Helper()
	out := psql(t, "copydb", `SELECT e.id FROM audit_event e JOIN audit_sink s ON s.org_id = e.org_id
WHERE e.action NOT LIKE 'session.%' AND e.action NOT LIKE 'recording.%' AND `+where+" ORDER BY e.created_at, e.id")
	var ids []uuid.UUID
	for id := range strings.FieldsSeq(out) {
		ids = append(ids, uuid.MustParse(id))
	}
	return ids
}

func (*dbCopy) log(t *testing.T) string {
	t.Helper()
	out, err := st.Compose(context.Background(), "logs", "--no-log-prefix", "copy")
	require.NoError(t, err)
	return out
}

func psql(t *testing.T, service, sql string) string {
	t.Helper()
	out, err := st.ComposeIn(context.Background(), sql, "exec", "-T", service, "psql", "-U", "werbot", "-d", "werbot", "-qtAv", "ON_ERROR_STOP=1")
	require.NoError(t, err)
	return out
}

// transactions moves the transaction counter of a cluster n on.
func transactions(t *testing.T, service string, n int) {
	t.Helper()
	psql(t, service, fmt.Sprintf("DO $$ BEGIN FOR i IN 1..%d LOOP PERFORM pg_current_xact_id(); COMMIT; END LOOP; END $$", n))
}

// hits are the ports that something on the network of the copy connected to.
func (*dbCopy) hits(t *testing.T) []string {
	t.Helper()
	out, err := st.Compose(context.Background(), "logs", "--no-log-prefix", "trap")
	require.NoError(t, err)
	var ports []string
	for line := range strings.Lines(out) {
		if port, ok := strings.CutPrefix(strings.TrimSpace(line), "hit "); ok {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

func (c *dbCopy) stopped(t *testing.T) *werbotv1.Outbound {
	t.Helper()
	res, err := c.api.System.GetFeatures(context.Background(), connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
	require.NoError(t, err)
	return res.Msg.GetOutbound()
}

// addTarget creates an SSH resource of alice on the built-in gateway of the copy. Its host is the trap.
func (c *dbCopy) addTarget(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	pools, err := c.api.Gateways.ListGateways(ctx, connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err)
	i := slices.IndexFunc(pools.Msg.GetGateways(), func(g *werbotv1.Gateway) bool { return g.GetName() == "local" })
	require.GreaterOrEqual(t, i, 0, "the pool of the built-in gateway")
	cfg, err := anypb.New(&sshv1.Config{Host: "target", Port: 2222, Login: "werbot"})
	require.NoError(t, err)
	res, err := c.api.Resources.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: "outside", Type: "ssh", GatewayId: pools.Msg.GetGateways()[i].GetId(), Config: cfg}))
	require.NoError(t, err)
	id := res.Msg.GetResource().GetId()
	_, err = c.api.Resources.SetCredential(ctx, connect.NewRequest(&werbotv1.SetCredentialRequest{ResourceId: id, Kind: "password", Value: []byte("x")}))
	require.NoError(t, err)
	_, err = c.api.Access.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: st.AliceID.String(), ResourceId: id}))
	require.NoError(t, err)
}

// exec runs a command on the target of the copy through its built-in gateway.
func (c *dbCopy) exec() string {
	cl, err := gossh.Dial("tcp", net.JoinHostPort(c.host, "2222"), st.clientConfig("alice+outside", gossh.InsecureIgnoreHostKey())) //nolint:gosec // the pool of the copy has a key of its own
	if err != nil {
		return err.Error()
	}
	defer cl.Close()
	out, _, err := run(cl, "hostname")
	if err != nil {
		return err.Error()
	}
	return out
}

// TestScenarioDatabaseCopy: a dump of the database in another cluster, started with the
// environment of the installation while that works. The copy says that it is one and does
// not reach the storage, a target, a mail server, an audit sink or a feed; the installation
// does not notice it. Once the operator confirms the copy, all of that happens, and the sink
// gets first the events that waited in the dump, then the new ones, each once.
func TestScenarioDatabaseCopy(t *testing.T) {
	st.Healthy(t)
	transactions(t, "postgres", ahead)
	t.Run("transaction counter below the installation's", func(t *testing.T) {
		assert.Equal(t, 1, databaseCopy(t, 0), "the export goes on from another counter")
	})
	t.Run("transaction counter above it", func(t *testing.T) {
		assert.Zero(t, databaseCopy(t, 2*ahead))
	})
}

// databaseCopy runs the scenario with a cluster that has made n transactions more, and
// returns how often its server put the export in order.
func databaseCopy(t *testing.T, n int) int {
	t.Helper()
	ctx := context.Background()
	rcv := p3stand.StartReceiver(t, CertDir, 0)
	secret := export.NewWebhookSecret()
	rcv.SetSecret(secret)
	res, err := st.Edge.AuditSinks.Create(ctx, connect.NewRequest(&werbotv1.AuditSinkServiceCreateRequest{Sink: sinkOf(rcv, true), Secret: secret}))
	require.NoError(t, err)
	sink := res.Msg.GetSink()
	t.Cleanup(func() {
		_, err := st.Edge.AuditSinks.Delete(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceDeleteRequest{Id: sink.GetId()}))
		assert.NoError(t, err)
	})
	enable := func(on bool) {
		upd := sinkOf(rcv, on)
		upd.Id = sink.GetId()
		_, err := st.Edge.AuditSinks.Update(ctx, connect.NewRequest(&werbotv1.AuditSinkServiceUpdateRequest{Sink: upd}))
		require.NoError(t, err)
	}
	session := func() uuid.UUID { // of the installation, with its recording
		out, code := Exec(t, st.Dial(t, st.Addr(t, "nginx", 2201), "alice+target"), "hostname")
		require.Equal(t, "target\n", out)
		require.Zero(t, code)
		id, _, _ := st.LastSession(t, st.Resources["target"])
		st.WaitEnded(t, id, "closed", UploadDrain)
		st.WaitVerified(t, id, UploadDrain)
		return id
	}
	before := session()
	require.Eventually(t, func() bool { return len(rcv.UIDs()) > 0 }, time.Minute, time.Second)
	enable(false) // from here events wait for the sink
	st.UpdateLabels(t, []uuid.UUID{st.Resources["target2"]}, 1)
	sinkURL, err := url.Parse(rcv.URL)
	require.NoError(t, err)

	c := startCopy(t, n, sinkURL, secret)
	require.NotEmpty(t, c.old)
	enable(true)
	out := c.stopped(t)
	assert.True(t, out.GetStopped())
	assert.Contains(t, out.GetInstallation().GetChanged(), "cluster")
	assert.Contains(t, c.log(t), "installation is not confirmed: sessions, mail, background jobs and deletions are stopped")
	c.addTarget(t) // an audit event for the sink too
	_, err = c.api.Auth.RequestPasswordReset(ctx, connect.NewRequest(&werbotv1.RequestPasswordResetRequest{Email: "alice@example.com"}))
	require.NoError(t, err)
	assert.Equal(t, heldText+"\r\n", c.exec())
	after := session()
	time.Sleep(quiet)
	assert.Empty(t, c.hits(t), "the ports that the copy connected to")
	assert.Empty(t, c.sink.UIDs())
	assert.Zero(t, c.sink.Rejected())
	assert.Subset(t, rcv.UIDs(), c.old, "the installation exports its events")

	change := confirm(t, "copy")
	t.Log(change)
	assert.Contains(t, change, "emails in the queue: 1\n")
	assert.Eventually(t, func() bool { return !c.stopped(t).GetStopped() }, 30*time.Second, time.Second)
	require.Eventually(t, func() bool { return strings.Contains(c.exec(), "Connection to outside failed") }, time.Minute, time.Second)
	assert.Eventually(t, func() bool { return len(c.hits(t)) == 4 }, time.Minute, time.Second, "positive control")
	t.Logf("the confirmed copy connected to %v", c.hits(t))
	c.exports(t)
	for _, id := range []uuid.UUID{before, after} {
		st.WaitVerified(t, id, UploadDrain)
	}
	return strings.Count(c.log(t), "the audit export goes on from another counter of PostgreSQL")
}

// exports writes one more event and requires that the sink got what waited in the dump, then
// what the copy wrote, each once, also after another start.
func (c *dbCopy) exports(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := c.api.Gateways.CreateGateway(ctx, connect.NewRequest(&werbotv1.CreateGatewayRequest{Name: "after"}))
	require.NoError(t, err)
	want := c.events(t, "e.created_at >= (SELECT created_at FROM audit_event WHERE id = '"+c.old[0].String()+"')")
	require.Greater(t, len(want), len(c.old))
	require.Equal(t, c.old, want[:len(c.old)])
	assert.Eventually(t, func() bool { return len(c.sink.UIDs()) >= len(want) }, time.Minute, time.Second)
	_, err = st.Compose(ctx, "restart", "copy")
	require.NoError(t, err)
	c.ready(t)
	time.Sleep(15 * time.Second) // three exports
	assert.Equal(t, want, c.sink.UIDs())
	t.Logf("the sink got %d events of the dump, then %d new ones", len(c.old), len(want)-len(c.old))
}
