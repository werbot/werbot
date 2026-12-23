package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/policy"
)

// Of all types only a cluster runs its commands in child sessions alone, here, where
// the binary registers every type; noconnect is a fake of these tests.
func TestChildExecTypes(t *testing.T) {
	var got []string
	for _, typ := range connector.Types() {
		if typ.ChildExec() {
			got = append(got, typ.Name)
		}
	}
	assert.Equal(t, []string{"kubernetes", "noconnect"}, got)
}

// ruleStand has the host "srv" and the cluster "prod" with the same rules.
type ruleStand struct {
	stage4
	ctx       context.Context
	org, user uuid.UUID
	srv, prod uuid.UUID
}

func newRuleStand(t *testing.T) *ruleStand {
	t.Helper()
	s := &ruleStand{stage4: newStage4(t, slog.New(slog.DiscardHandler))}
	s.ctx, s.org, s.user = s.stage4.org(t, "owner")
	gw := dbtest.Gateway(t, s.pool, s.org, "gw")
	srv, err := s.d.Inventory.Create(s.ctx, s.org, inventory.CreateInput{Name: "srv", Type: "ssh", GatewayID: &gw, Config: &sshv1.Config{Host: "db.internal", Login: "root"}})
	require.NoError(t, err)
	prod, err := s.d.Inventory.Create(s.ctx, s.org, inventory.CreateInput{Name: "prod", Type: "kubernetes", GatewayID: &gw,
		Config: &kubernetesv1.Config{Mode: "kubeconfig", Server: "https://127.0.0.1:1"}})
	require.NoError(t, err)
	s.srv, s.prod = srv.ID, prod.ID
	for _, id := range []uuid.UUID{s.srv, s.prod} {
		s.bind(s.ctx, t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: s.user.String(), ResourceId: id.String()})
	}
	return s
}

func (s *ruleStand) command(t *testing.T, effect string, classes ...string) {
	t.Helper()
	_, err := s.d.Policy.CreateCommandRule(s.ctx, s.org, policy.CommandRuleInput{Name: "c" + uuid.NewString()[:8], Subjects: policy.Subjects{AllUsers: true},
		Selector: policy.Selector{ResourceIDs: []uuid.UUID{s.srv, s.prod}}, Classes: classes, Effect: effect})
	require.NoError(t, err)
}

func (s *ruleStand) path(t *testing.T, effect, access string) {
	t.Helper()
	_, err := s.d.Policy.CreatePathRule(s.ctx, s.org, policy.PathRuleInput{Name: "p" + uuid.NewString()[:8], Subjects: policy.Subjects{AllUsers: true},
		Selector: policy.Selector{ResourceIDs: []uuid.UUID{s.srv, s.prod}}, Paths: []string{"/srv/**"}, Access: access, Effect: effect})
	require.NoError(t, err)
}

func (s *ruleStand) clear(t *testing.T) {
	t.Helper()
	for _, table := range []string{"command_rule", "path_rule"} {
		_, err := s.pool.Exec(s.ctx, "DELETE FROM "+table+" WHERE org_id = $1", s.org)
		require.NoError(t, err)
	}
}

// verdict is what "Test a command" says of command on resource: 0 allowed, 1 after an
// approval, 2 refused.
func (s *ruleStand) verdict(t *testing.T, resource uuid.UUID, command string) int {
	t.Helper()
	r, err := s.d.Policy.TestCommand(s.ctx, s.org, s.user, resource, command, "", netip.MustParseAddr("10.1.2.3"), monday10)
	require.NoError(t, err)
	switch {
	case r.Allow:
		return 0
	case slices.Equal(r.Obligations, []string{policy.ObligationApproval}):
		return 1
	}
	return 2
}

// The same rules never treat a command in a cluster milder than on a host: a shell
// whose lines nobody checks least of all.
func TestClusterCommandsNoMilder(t *testing.T) {
	s := newRuleStand(t)
	shells := []string{"sh", "bash -s", "sh -c 'rm -rf /srv'", "python3 -", "env sh"}
	commands := append(slices.Clone(shells), "ls", "ls /srv", "cat /etc/hosts", "cat a", "cat ~/a", "rm -rf /srv/a", "tar cf - /srv", "tar -xmf - -C /srv",
		"curl http://other.internal/", "id") // db.internal is the host itself
	compare := func(rule string) {
		for _, c := range commands {
			assert.GreaterOrEqual(t, s.verdict(t, s.prod, c), s.verdict(t, s.srv, c), "%s: %s", rule, c)
		}
	}
	compare("no rule")
	for _, c := range commands {
		require.Zero(t, s.verdict(t, s.prod, c), "positive control: %s", c)
	}
	for effect, want := range map[string]int{"approval": 1, "deny": 2} {
		for _, class := range shellclass.Classes() {
			s.clear(t)
			s.command(t, effect, string(class))
			compare(fmt.Sprint(effect, " ", class))
			if class != shellclass.Opaque {
				continue
			}
			for _, c := range shells {
				if c != "sh -c 'rm -rf /srv'" { // its lines are known
					assert.Equal(t, want, s.verdict(t, s.prod, c), "%s opaque: %s", effect, c)
				}
			}
		}
		s.clear(t)
		s.command(t, effect, "destructive")
		assert.Equal(t, want, s.verdict(t, s.prod, "sh -c 'rm -rf /srv'"))
	}
}

// "Test a command" on a cluster: a path that depends on the home or the working folder
// meets every folder rule of its access; the working folder of the request is not used.
func TestClusterPathRules(t *testing.T) {
	s := newRuleStand(t)
	for effect, held := range map[string]int{"only": 2, "deny": 2, "approval": 1} {
		s.clear(t)
		s.path(t, effect, "any")
		inside, outside := held, 0
		if effect == "only" {
			inside, outside = 0, held
		}
		assert.Equal(t, inside, s.verdict(t, s.prod, "cat /srv/a"), effect)
		assert.Equal(t, outside, s.verdict(t, s.prod, "cat /etc/a"), effect)
		for _, c := range []string{"cat a", "cat ~/a", "cat ../a", "ls", "tar cf - data", "tar -xmf -"} {
			assert.Equal(t, held, s.verdict(t, s.prod, c), "%s: %s", effect, c)
		}
		s.clear(t)
		s.path(t, effect, "write")
		assert.Zero(t, s.verdict(t, s.prod, "cat a"), "%s: a read is not for a rule on writing", effect)
		assert.Equal(t, held, s.verdict(t, s.prod, "touch a"), effect)
	}
	s.clear(t)
	s.path(t, "deny", "any")
	r, err := s.d.Policy.TestCommand(s.ctx, s.org, s.user, s.prod, "cat a", "/etc", netip.MustParseAddr("10.1.2.3"), monday10)
	require.NoError(t, err)
	assert.False(t, r.Allow)
	assert.Empty(t, r.Paths)
	assert.Equal(t, []string{"opaque", "read"}, r.Classes)
	assert.Len(t, r.PathHits, 1)
}

var permitAgents = regexp.MustCompile(`(?s)permit \(principal is Werbot::Agent.*?;\n`)

// Nothing opens a cluster to agents: no list, no decision and no compiled permit, also
// under a rule that allows them every class of command there.
func TestClusterClosedToAgents(t *testing.T) {
	s := newRuleStand(t)
	agent, ip := dbtest.Agent(t, s.pool, s.org, s.user, "a1"), netip.MustParseAddr("10.1.2.3")
	all := make([]string, 0, 8)
	for _, c := range shellclass.Classes() {
		all = append(all, string(c))
	}
	for _, effect := range []string{"", "allow", "approval"} {
		if effect != "" {
			_, err := s.d.Policy.CreateCommandRule(s.ctx, s.org, policy.CommandRuleInput{Name: effect, Subjects: policy.Subjects{AllAgents: true},
				Selector: policy.Selector{ResourceIDs: []uuid.UUID{s.srv, s.prod}}, Classes: all, Effect: effect})
			require.NoError(t, err)
		}
		got, err := s.d.Policy.AgentResources(s.ctx, s.org, agent, ip, monday10)
		require.NoError(t, err)
		assert.Contains(t, got, s.srv, "positive control")
		assert.NotContains(t, got, s.prod, effect)
		on, err := s.d.Policy.TestCommandAgent(s.ctx, s.org, agent, s.srv, "id", "", ip, monday10)
		require.NoError(t, err)
		assert.Equal(t, effect != "approval", on.Allow, "positive control")
		on, err = s.d.Policy.TestCommandAgent(s.ctx, s.org, agent, s.prod, "id", "", ip, monday10)
		require.NoError(t, err)
		assert.False(t, on.Allow || len(on.Obligations) > 0, effect)

		snap, err := s.d.Policy.Snapshot(s.ctx, s.org)
		require.NoError(t, err)
		_, text, err := policy.Compile(snap)
		require.NoError(t, err)
		permits := permitAgents.FindAllString(text, -1)
		require.NotEmpty(t, permits)
		for _, p := range permits {
			assert.NotContains(t, p, "kubernetes.", effect)
		}
		assert.Contains(t, strings.Join(permits, ""), `"ssh.exec"`, "positive control")
	}
}
