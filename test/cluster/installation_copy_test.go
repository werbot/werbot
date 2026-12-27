//go:build cluster

package cluster

import (
	"context"
	"fmt"
	"net"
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
// order of their numbers: the counter of the installation goes this far before the sink is
// created, that of the copy twice as far, above the position of the sink.
const ahead = 20000

// dbCopy is the server `copy` on a dump of the stand's database. It has the environment of
// the others, but on its network every name outside is the trap.
type dbCopy struct {
	api  API
	host string
}

// startCopy restores a dump into an empty cluster and starts the server on it, with jobs
// that waited when the dump was made. ports are those of the trap.
func startCopy(t *testing.T, ports ...string) *dbCopy {
	t.Helper()
	ctx := context.Background()
	st.env["TRAP_PORTS"] = strings.Join(ports, " ")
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
INSERT INTO river_job (kind, queue, args, max_attempts) VALUES ('recording.retention', 'recordings', '{}', 1);`)
	transactions(t, "copydb", 2*ahead)

	_, err = st.Compose(ctx, "up", "-d", "copy")
	require.NoError(t, err)
	id, err := st.Compose(ctx, "ps", "-q", "copy")
	require.NoError(t, err)
	ip, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", strings.TrimSpace(id)).Output() //nolint:gosec // container id from compose
	require.NoError(t, err)
	c := &dbCopy{host: strings.TrimSpace(string(ip))} // an internal network publishes no port: only this host reaches it
	edge, err := url.Parse(st.Edge.BaseURL)
	require.NoError(t, err)
	c.api = st.NewAPI("http://"+net.JoinHostPort(c.host, "8080"), st.Edge.HTTP.Jar.Cookies(edge)[0].Value)
	require.Eventually(t, func() bool { return Ready(net.JoinHostPort(c.host, "8080")) == 200 }, time.Minute, 500*time.Millisecond)
	return c
}

func psql(t *testing.T, service, sql string) {
	t.Helper()
	_, err := st.ComposeIn(context.Background(), sql, "exec", "-T", service, "psql", "-U", "werbot", "-d", "werbot", "-qv", "ON_ERROR_STOP=1")
	require.NoError(t, err)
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
// does not notice it. Once the operator confirms the copy, all of that happens.
func TestScenarioDatabaseCopy(t *testing.T) {
	st.Healthy(t)
	ctx := context.Background()
	transactions(t, "postgres", ahead)
	rcv := p3stand.StartReceiver(t, CertDir, 0)
	secret := export.NewWebhookSecret()
	rcv.SetSecret(secret)
	sink, err := st.Edge.AuditSinks.Create(ctx, connect.NewRequest(&werbotv1.AuditSinkServiceCreateRequest{Sink: sinkOf(rcv, true), Secret: secret}))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := st.Edge.AuditSinks.Delete(context.Background(), connect.NewRequest(&werbotv1.AuditSinkServiceDeleteRequest{Id: sink.Msg.GetSink().GetId()}))
		assert.NoError(t, err)
	})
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
	sinkURL, err := url.Parse(rcv.URL)
	require.NoError(t, err)

	c := startCopy(t, "25", "443", "2222", "8333", sinkURL.Port())
	out := c.stopped(t)
	assert.True(t, out.GetStopped())
	assert.Contains(t, out.GetInstallation().GetChanged(), "cluster")
	log, err := st.Compose(ctx, "logs", "--no-log-prefix", "copy")
	require.NoError(t, err)
	assert.Contains(t, log, "installation is not confirmed: sessions, mail, background jobs and deletions are stopped")
	c.addTarget(t) // an audit event for the sink too
	_, err = c.api.Auth.RequestPasswordReset(ctx, connect.NewRequest(&werbotv1.RequestPasswordResetRequest{Email: "alice@example.com"}))
	require.NoError(t, err)
	assert.Equal(t, heldText+"\r\n", c.exec())
	exported := len(rcv.UIDs())
	after := session()
	st.UpdateLabels(t, []uuid.UUID{st.Resources["target2"]}, 1) // an event for the sink
	time.Sleep(quiet)
	assert.Empty(t, c.hits(t), "the ports that the copy connected to")
	require.Eventually(t, func() bool { return len(rcv.UIDs()) > exported }, time.Minute, time.Second, "the installation exports its events")

	change := confirm(t, "copy")
	t.Log(change)
	assert.Contains(t, change, "emails in the queue: 1\n")
	assert.Eventually(t, func() bool { return !c.stopped(t).GetStopped() }, 30*time.Second, time.Second)
	require.Eventually(t, func() bool { return strings.Contains(c.exec(), "Connection to outside failed") }, time.Minute, time.Second)
	assert.Eventually(t, func() bool { return len(c.hits(t)) == 5 }, time.Minute, time.Second, "positive control")
	t.Logf("the confirmed copy connected to %v", c.hits(t))
	for _, id := range []uuid.UUID{before, after} {
		st.WaitVerified(t, id, UploadDrain)
	}
}
