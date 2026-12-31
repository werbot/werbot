//go:build cluster || load || redteam

package cluster

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/test/internal/imagepull"
	"github.com/werbot/werbot/test/internal/p3stand"
)

// Values of the phase-3 stand (stage 26). The markers are test-only secrets:
// tests look for them only where they must or must not be, compare them with
// strings.Contains and never print them.
const (
	DBMarker       = "rt-db-7c1e"    // primary password of the database targets
	VaultMarker    = "rt-vault-52aa" // password of vault_app, kept only in OpenBao
	UpstreamMarker = "rt-up-3d90"    // X-Api-Key jira sends to the MCP upstream
	QueryWait      = dbquery.PendingAfter
	RerunTTL       = access.AgentApprovalReuse
	// MCPResource is the resource of the server's /mcp, the audience of an MCP
	// token: WERBOT_PUBLIC_URL of docker-compose.yaml plus /mcp.
	MCPResource = "http://nginx/mcp"
	// sshTargetSecret is the sshtarget -password of docker-compose.yaml;
	// vault-ssh reads it from OpenBao.
	sshTargetSecret = "rt-secret-9f31c0a8" //nolint:gosec // test-only marker, see above
)

// p3Services are the services of test/targets/phase3.yaml.
var p3Services = []string{"pgtarget", "mysqltarget", "redistarget", "openbao", "hosttarget", "hosttarget2", "cimd", "apitls"}

// Phase3 is the phase-3 part of the stand, set up once per process.
type Phase3 struct {
	// Resources by name: prod-db, prod-mysql, prod-redis (env=prod databases),
	// jira (mcp), host-web (enrolled host), host-bare, vault-db, vault-ssh.
	Resources map[string]uuid.UUID
	Upstream  *mcptest.Upstream // in the test process, behind jira
	// ApprovalRule is the id of the rule that makes agents' write queries on
	// the databases wait for a person (AddQueryApprovalRule).
	ApprovalRule string
}

var (
	phase3Once sync.Once
	phase3     *Phase3
	errPhase3  error
)

// SetupPhase3 brings the phase-3 targets up on the first call of the
// process and returns them: it builds werbot for the hosts, enables the
// profile p3 and the markers, starts the targets, seeds Redis, starts the
// MCP upstream, creates the resources (p3stand.SetupTargets) and the query
// approval rule. A failed setup fails every later call too.
func (s *Stand) SetupPhase3(t testing.TB) *Phase3 {
	t.Helper()
	phase3Once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		phase3, errPhase3 = s.setupPhase3(ctx)
	})
	if errPhase3 != nil {
		t.Fatalf("phase-3 stand: %v", errPhase3)
	}
	return phase3
}

func (s *Stand) setupPhase3(ctx context.Context) (*Phase3, error) {
	if err := BuildWerbotLinux(ctx); err != nil {
		return nil, err
	}
	s.EnablePhase3()
	if err := imagepull.Run(ctx, nil, filepath.Join(standDir, "..", "targets", "phase3.yaml")); err != nil { // the base of hosttarget
		return nil, err
	}
	// Built by the first up, the sshd image labels its containers with the
	// digest the build reports; every later up (Healthy) reads the local
	// image's digest, which differs, and recreates them, losing the host
	// enrollment (docker/compose#13636). Built before, every up reads the same.
	// hosttarget builds the image hosttarget2 runs (test/targets/phase3.yaml).
	if _, err := s.Compose(ctx, "build", "hosttarget"); err != nil {
		return nil, err
	}
	if err := s.pull(ctx, p3Services...); err != nil { // after the build: hosttarget2 has no build of its own
		return nil, err
	}
	if _, err := s.Compose(ctx, append([]string{"up", "-d", "--wait"}, p3Services...)...); err != nil {
		return nil, err
	}
	if _, err := s.ComposeIn(ctx, "", "exec", "-T", "redistarget", "redis-cli", "MSET", "order:1", "widget", "order:2", "gadget", "order:3", "gizmo"); err != nil {
		return nil, err
	}
	up, err := p3stand.StartUpstream(CertDir)
	if err != nil {
		return nil, err
	}
	ca, err := p3stand.CAPEM(CertDir)
	if err != nil {
		return nil, err
	}
	bao, err := s.port(ctx, "openbao", 8200)
	if err != nil {
		return nil, err
	}
	ids, err := p3stand.SetupTargets(ctx, p3stand.Clients{Resources: s.Edge.Resources, Access: s.Edge.Access, Policy: s.Edge.Policy,
		Hosts: s.Edge.Hosts, SecretStores: s.Edge.SecretStores}, p3stand.Env{
		Pool: s.PoolID, User: s.AliceID, CAPEM: ca, UpstreamURL: up.URL, UpstreamKey: UpstreamMarker, BaoAddr: "http://" + bao,
		DBMarker: DBMarker, VaultMarker: VaultMarker, SSHSecret: sshTargetSecret, Enroll: s.enrollHost,
	})
	if err != nil {
		return nil, err
	}
	p := &Phase3{Resources: ids, Upstream: up}
	return p, p.AddQueryApprovalRule(ctx, s.Edge)
}

// EnablePhase3 adds the profile p3 and the markers to the stand's
// interpolation environment: every later compose call (Healthy, Down,
// logs) sees the phase-3 services.
func (s *Stand) EnablePhase3() {
	s.env["COMPOSE_PROFILES"] = "p3"
	s.env["DB_MARKER"] = DBMarker
	s.env["VAULT_MARKER"] = VaultMarker
}

// enrollHost runs werbot host enroll for host-web in hosttarget against the
// API's TLS front, with token on stdin, then makes sshd read its new
// configuration. Enrolling again is idempotent, so a try that fails while
// apitls starts is repeated.
func (s *Stand) enrollHost(ctx context.Context, token string) error {
	enroll := []string{"exec", "-T", "hosttarget", "werbot", "host", "enroll", "--server", "https://apitls", "--token-file", "-",
		"--principal", "hosttarget", "--register", "--name", "host-web", "--login", "alice", "--no-restart"}
	if err := poll(ctx, time.Minute, func(ctx context.Context) error {
		_, err := s.ComposeIn(ctx, token, enroll...)
		return err
	}); err != nil {
		return fmt.Errorf("werbot host enroll: %w", err)
	}
	_, err := s.ComposeIn(ctx, "", "exec", "-T", "hosttarget", "kill", "-HUP", "1")
	return err
}

// AddQueryApprovalRule creates the rule under which a write query of an
// agent on prod-db, prod-mysql or prod-redis waits for a person, and keeps
// its id in p.ApprovalRule (preflight 26: C36).
func (p *Phase3) AddQueryApprovalRule(ctx context.Context, api API) error {
	dbs := make([]string, 0, 3)
	for _, name := range []string{"prod-db", "prod-mysql", "prod-redis"} {
		dbs = append(dbs, p.Resources[name].String())
	}
	res, err := api.Policy.CreateCommandRule(ctx, connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: "p3-query-approval", Subjects: &werbotv1.Subjects{AllAgents: true}, Classes: []string{"write"}, Effect: "approval",
		Message: "write to prod needs approval", ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: dbs},
	}))
	if err != nil {
		return fmt.Errorf("query approval rule: %w", err)
	}
	p.ApprovalRule = res.Msg.GetRule().GetId()
	return nil
}

// MCPToken returns a new MCP access token of the stand's remote client
// (p3stand.CIMDClientID), consented by alice: each one opens its own client
// session, so the first call made with it starts its own agent run.
func (s *Stand) MCPToken(t testing.TB) string {
	t.Helper()
	tok, err := p3stand.MCPToken(t.Context(), s.Edge.HTTP, s.Edge.BaseURL, MCPResource, p3stand.CIMDClientID)
	require.NoError(t, err, "MCP token")
	return tok
}

// RemoteAgent connects a remote MCP client to /mcp through the API front
// (Edge) with a new MCPToken, after SetupPhase3 (the client's metadata
// document is served by cimd); Cleanup closes it. Its run lasts until it
// ends like any run: closing the client does not end it.
func (s *Stand) RemoteAgent(t testing.TB) *p3stand.RemoteMCP {
	t.Helper()
	r, err := p3stand.DialMCP(t.Context(), s.Edge.BaseURL, s.MCPToken(t))
	require.NoError(t, err, "connect to /mcp")
	t.Cleanup(func() { _ = r.Close() })
	return r
}
