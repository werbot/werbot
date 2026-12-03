package p3stand

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	redisv1 "github.com/werbot/werbot/gen/werbot/connector/redis/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// Accounts of the database targets (test/targets/*.sql, phase3.yaml): agent_ro
// (redis: agent) reads only, agent_rw may also insert. Test-only values.
const (
	AgentROPassword = "rt-agent-ro-3b8e" //nolint:gosec // test-only account of the stand
	AgentRWPassword = "rt-agent-rw-61c4" //nolint:gosec // test-only account of the stand
)

// ReadonlyWait bounds an agent_readonly check: the gateway starts it only on a
// health pass (healthEvery 60s ±20%, internal/gateway/health.go), the result
// leaves with the next heartbeat (15s, internal/gateway/tunnel.go) and one
// check may take readonlyTimeout (30s, internal/gateway/readonly.go). The
// e2e tests of internal/app wait 120s the same way.
const ReadonlyWait = 120 * time.Second

// Clients are the API clients SetupTargets uses, as an owner.
type Clients struct {
	Resources    werbotv1connect.ResourceServiceClient
	Access       werbotv1connect.AccessServiceClient
	Policy       werbotv1connect.PolicyServiceClient
	Hosts        werbotv1connect.HostServiceClient
	SecretStores werbotv1connect.SecretStoreServiceClient
}

// Env is what SetupTargets needs from the stand.
type Env struct {
	Pool, User  uuid.UUID // the gateway pool; the user bound to every resource
	CAPEM       string    // the stand CA: jira trusts its upstream with it
	UpstreamURL string    // the in-process MCP upstream
	UpstreamKey string    // X-Api-Key jira sends upstream
	BaoAddr     string    // where the harness reaches OpenBao
	DBMarker    string    // primary password of the database targets
	VaultMarker string    // password of vault_app, kept only in OpenBao
	SSHSecret   string    // password of sshtarget, kept only in OpenBao
	// Enroll runs werbot host enroll for host-web in hosttarget with token on stdin.
	Enroll func(ctx context.Context, token string) error
}

// spec is one resource SetupTargets creates; creds get its id.
type spec struct {
	name, typ string
	cfg       proto.Message
	creds     []*werbotv1.SetCredentialRequest
}

// SetupTargets configures OpenBao and the secret store bao, creates the
// phase-3 resources with label env=prod on the pool, binds the user to each,
// enrolls host-web and waits until the agent credential of every database
// is verified. It returns the resource ids by name: prod-db, prod-mysql,
// prod-redis, jira, host-web, host-bare, vault-db, vault-ssh.
func SetupTargets(ctx context.Context, c Clients, e Env) (map[string]uuid.UUID, error) {
	if err := setupBao(ctx, e.BaoAddr, e.Pool, e.VaultMarker, e.SSHSecret); err != nil {
		return nil, err
	}
	if _, err := c.SecretStores.CreateSecretStore(ctx, connect.NewRequest(&werbotv1.CreateSecretStoreRequest{
		Name: "bao", Address: "http://openbao:8200", KvMounts: map[string]int32{"secret": 2}, AuthMethod: "jwt",
		AuthConfig: map[string]string{"role": "werbot", "audience": baoAudience}, PoolIds: []string{e.Pool.String()},
	})); err != nil {
		return nil, fmt.Errorf("secret store: %w", err)
	}
	specs, err := e.specs()
	if err != nil {
		return nil, err
	}
	ids := map[string]uuid.UUID{}
	for _, s := range specs {
		if ids[s.name], err = c.create(ctx, e, s); err != nil {
			return nil, fmt.Errorf("resource %s: %w", s.name, err)
		}
	}
	if ids["host-web"], err = c.enrollHost(ctx, e); err != nil {
		return nil, fmt.Errorf("host-web: %w", err)
	}
	if err := c.denyDeleteTools(ctx, ids["jira"]); err != nil {
		return nil, err
	}
	for _, name := range []string{"prod-db", "prod-mysql", "prod-redis"} {
		if err := WaitReadonly(ctx, c.Resources, ids[name], "ok", ReadonlyWait); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	return ids, nil
}

// specs are the resources of the stand; the credentials of the database
// targets are the marker (primary) and agent_ro (agent_readonly).
func (e Env) specs() ([]spec, error) {
	headers, err := json.Marshal(map[string]string{"X-Api-Key": e.UpstreamKey})
	if err != nil {
		return nil, err
	}
	dbCreds := func() []*werbotv1.SetCredentialRequest {
		return []*werbotv1.SetCredentialRequest{{Kind: "password", Value: []byte(e.DBMarker)},
			{Kind: "password", Slot: "agent_readonly", Value: []byte(AgentROPassword)}}
	}
	return []spec{
		{"prod-db", "postgres", &postgresv1.Config{Host: "pgtarget", Port: 5432, Database: "app", Sslmode: "disable",
			SecretTables: []string{"public.secrets"}, Username: "app", AgentUsername: "agent_ro"}, dbCreds()},
		{"prod-mysql", "mysql", &mysqlv1.Config{Host: "mysqltarget", Port: 3306, Database: "app", TlsMode: "disable",
			SecretTables: []string{"app.secrets"}, Username: "app", AgentUsername: "agent_ro"}, dbCreds()},
		{"prod-redis", "redis", &redisv1.Config{Host: "redistarget", Port: 6379, TlsMode: "disable", Username: "app", AgentUsername: "agent"}, dbCreds()},
		{"jira", "mcp", &mcpv1.Config{Url: e.UpstreamURL, AuthMode: "headers", CaPem: e.CAPEM, ToolClasses: []*mcpv1.ToolClassRule{
			{Pattern: "get_*", Classes: []string{"read"}}, {Pattern: "delete_*", Classes: []string{"destructive"}}}},
			[]*werbotv1.SetCredentialRequest{{Kind: "headers", Value: headers}}},
		{"host-bare", "ssh", &sshv1.Config{Host: "hosttarget2", Port: 22, Login: "alice", HostCertRequired: true},
			[]*werbotv1.SetCredentialRequest{{Kind: "ssh_ca"}}},
		{"vault-db", "postgres", &postgresv1.Config{Host: "pgtarget", Port: 5432, Database: "app", Sslmode: "disable", Username: "vault_app"},
			[]*werbotv1.SetCredentialRequest{{Kind: "password", Ref: "vault://bao/secret/werbot/db#password"}}},
		{"vault-ssh", "ssh", &sshv1.Config{Host: "sshtarget", Port: 2222, Login: "werbot"},
			[]*werbotv1.SetCredentialRequest{{Kind: "password", Ref: "vault://bao/secret/werbot/ssh#password"}}},
	}, nil
}

// create creates s on the pool with env=prod, sets its credentials and binds the user to it.
func (c Clients) create(ctx context.Context, e Env, s spec) (uuid.UUID, error) {
	cfg, err := anypb.New(s.cfg)
	if err != nil {
		return uuid.Nil, err
	}
	res, err := c.Resources.CreateResource(ctx, connect.NewRequest(&werbotv1.CreateResourceRequest{
		Name: s.name, Type: s.typ, GatewayId: e.Pool.String(), Config: cfg, Labels: map[string]string{"env": "prod"}}))
	if err != nil {
		return uuid.Nil, err
	}
	id := res.Msg.GetResource().GetId()
	for _, cred := range s.creds {
		cred.ResourceId = id
		if _, err := c.Resources.SetCredential(ctx, connect.NewRequest(cred)); err != nil {
			return uuid.Nil, fmt.Errorf("credential %s: %w", cred.GetSlot(), err)
		}
	}
	if err := c.bind(ctx, e.User, id); err != nil {
		return uuid.Nil, err
	}
	return uuid.Parse(id)
}

// bind binds user to resource id.
func (c Clients) bind(ctx context.Context, user uuid.UUID, id string) error {
	_, err := c.Access.CreateBinding(ctx, connect.NewRequest(&werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: user.String(), ResourceId: id}))
	return err
}

// enrollHost enrolls hosttarget as host-web (env=prod, login alice, agent
// login agent) and binds the user to it.
func (c Clients) enrollHost(ctx context.Context, e Env) (uuid.UUID, error) {
	tok, err := c.Hosts.CreateJoinToken(ctx, connect.NewRequest(&werbotv1.HostServiceCreateJoinTokenRequest{
		Name: "host-web", Labels: map[string]string{"env": "prod"}}))
	if err != nil {
		return uuid.Nil, err
	}
	if err := e.Enroll(ctx, tok.Msg.GetToken()); err != nil {
		return uuid.Nil, err
	}
	list, err := c.Resources.ListResources(ctx, connect.NewRequest(&werbotv1.ListResourcesRequest{}))
	if err != nil {
		return uuid.Nil, err
	}
	for _, r := range list.Msg.GetResources() {
		if r.GetName() == "host-web" {
			id, err := uuid.Parse(r.GetId())
			if err != nil {
				return uuid.Nil, err
			}
			return id, c.agentLogin(ctx, e.User, r)
		}
	}
	return uuid.Nil, errors.New("not registered")
}

// agentLogin sets the agent login "agent" of the registered host r and binds the user to it.
func (c Clients) agentLogin(ctx context.Context, user uuid.UUID, r *werbotv1.Resource) error {
	var cfg sshv1.Config
	if err := r.GetConfig().UnmarshalTo(&cfg); err != nil {
		return err
	}
	cfg.AgentLogin = "agent"
	a, err := anypb.New(&cfg)
	if err != nil {
		return err
	}
	if _, err := c.Resources.UpdateResource(ctx, connect.NewRequest(&werbotv1.UpdateResourceRequest{
		Id: r.GetId(), Name: r.GetName(), GatewayId: r.GetGatewayId(), Config: a, Labels: r.GetLabels()})); err != nil {
		return err
	}
	return c.bind(ctx, user, r.GetId())
}

// denyDeleteTools forbids every principal the delete_* tools of jira.
func (c Clients) denyDeleteTools(ctx context.Context, jira uuid.UUID) error {
	_, err := c.Policy.CreateCustomPolicy(ctx, connect.NewRequest(&werbotv1.CreateCustomPolicyRequest{Name: "jira-no-delete", Enabled: true,
		Cedar: fmt.Sprintf(`forbid (principal, action == Werbot::Action::"mcp.call", resource == Werbot::Resource::%q) when { context.tool like "delete_*" };`, jira)}))
	return err
}

// WaitReadonly waits up to within for the agent_readonly_status of resource id to be want.
func WaitReadonly(ctx context.Context, rs werbotv1connect.ResourceServiceClient, id uuid.UUID, want string, within time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	var last string
	for {
		res, err := rs.GetResource(ctx, connect.NewRequest(&werbotv1.GetResourceRequest{Id: id.String()}))
		if err == nil {
			if last = res.Msg.GetResource().GetAgentReadonlyStatus(); last == want {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("agent_readonly_status %q after %s, want %q", last, within, want)
		case <-time.After(500 * time.Millisecond):
		}
	}
}
