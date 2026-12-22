package kubeproxy_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/kubeproxy"
)

var devTeam = uuid.MustParse("0194f3a0-0000-7000-8000-0000000000de")

func groupOf(team string, groups ...string) *kubernetesv1.GroupMapping {
	return &kubernetesv1.GroupMapping{TeamId: team, Groups: groups}
}

// mapped is the config of a cluster whose members of ops are in the group ops.
func mapped() *kubernetesv1.Config {
	return &kubernetesv1.Config{Mode: "kubeconfig", Server: "https://k8s.example.test", CaPem: "ca",
		GroupMap: []*kubernetesv1.GroupMapping{groupOf(opsTeam.String(), "ops")}}
}

// inputs is what the sweeper asks about: a user in teams on a cluster with cfg.
func inputs(t *testing.T, cfg *kubernetesv1.Config, teams ...uuid.UUID) gateway.AccessRequest {
	t.Helper()
	return gateway.AccessRequest{Resource: resource(t, cfg), User: gateway.User{ID: aliceID, Login: "alice", TeamIDs: teams}}
}

// A session ends once another one would act in other groups of the cluster.
func TestSessionEndsOnGroupChange(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(*kubernetesv1.Config)
		had, has []uuid.UUID
		same     bool
	}{
		"nothing":                       {nil, []uuid.UUID{opsTeam}, []uuid.UUID{opsTeam}, true},
		"team left":                     {nil, []uuid.UUID{opsTeam, devTeam}, []uuid.UUID{devTeam}, false},
		"team joined":                   {nil, nil, []uuid.UUID{opsTeam}, false},
		"a team without groups":         {nil, []uuid.UUID{opsTeam}, []uuid.UUID{devTeam, opsTeam}, true},
		"group of the team changed":     {func(c *kubernetesv1.Config) { c.GroupMap[0].Groups = []string{"admins"} }, []uuid.UUID{opsTeam}, []uuid.UUID{opsTeam}, false},
		"group of everyone added":       {func(c *kubernetesv1.Config) { c.GroupMap = append(c.GroupMap, groupOf("*", "all")) }, nil, nil, false},
		"group of another team changed": {func(c *kubernetesv1.Config) { c.GroupMap = append(c.GroupMap, groupOf(devTeam.String(), "dev")) }, []uuid.UUID{opsTeam}, []uuid.UUID{opsTeam}, true},
		"map written in another way":    {func(c *kubernetesv1.Config) { c.GroupMap = append(c.GroupMap, groupOf("*", "ops")) }, []uuid.UUID{opsTeam}, nil, true},
		"a group that may not be sent":  {func(c *kubernetesv1.Config) { c.GroupMap[0].Groups = []string{"ops", "system:masters"} }, []uuid.UUID{opsTeam}, []uuid.UUID{opsTeam}, false},
	} {
		after := mapped()
		if tc.change != nil {
			tc.change(after)
		}
		require.Equal(t, tc.same, kubeproxy.New().SameInputs(inputs(t, mapped(), tc.had...), inputs(t, after, tc.has...)), name)
	}
	refused := mapped()
	refused.GroupMap = append(refused.GroupMap, groupOf("*", "system:masters"))
	require.False(t, kubeproxy.New().SameInputs(inputs(t, mapped()), inputs(t, refused)), "no group before, one that may not be sent now")
	require.False(t, kubeproxy.New().SameInputs(inputs(t, refused), inputs(t, mapped())), "the other way round")
}

// A session ends once the resource names another cluster or another way to it;
// a setting that is not read at its start keeps it.
func TestSessionEndsOnClusterChange(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*kubernetesv1.Config)
		same   bool
	}{
		"mode":          {func(c *kubernetesv1.Config) { c.Mode = "in_cluster" }, false},
		"server":        {func(c *kubernetesv1.Config) { c.Server = "https://k8s2.example.test" }, false},
		"CA":            {func(c *kubernetesv1.Config) { c.CaPem = "ca2" }, false},
		"no CA":         {func(c *kubernetesv1.Config) { c.CaPem = "" }, false},
		"slug":          {func(c *kubernetesv1.Config) { c.Slug = "prod" }, true},
		"system groups": {func(c *kubernetesv1.Config) { c.AllowSystemGroups = true }, true},
	} {
		after := mapped()
		tc.change(after)
		require.Equal(t, tc.same, kubeproxy.New().SameInputs(inputs(t, mapped(), opsTeam), inputs(t, after, opsTeam)), name)
	}
	named := &kubernetesv1.Config{Mode: "in_cluster"}
	require.True(t, kubeproxy.New().SameInputs(inputs(t, &kubernetesv1.Config{}), inputs(t, named)), "the default mode by its name")
	unread := func(teams ...uuid.UUID) gateway.AccessRequest {
		r := inputs(t, mapped(), teams...)
		r.Resource.Config = []byte("{")
		return r
	}
	require.False(t, kubeproxy.New().SameInputs(inputs(t, mapped()), unread()), "a config the gateway cannot read")
	require.False(t, kubeproxy.New().SameInputs(unread(), unread(opsTeam)), "nor could before")
}
