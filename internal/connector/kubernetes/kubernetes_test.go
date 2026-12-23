package kubernetes

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	kubernetesv1 "github.com/werbot/werbot/gen/werbot/connector/kubernetes/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
)

func kubeconfigMode(server string) *kubernetesv1.Config {
	return &kubernetesv1.Config{Mode: ModeKubeconfig, Server: server}
}

func mapping(team string, groups ...string) *kubernetesv1.GroupMapping {
	return &kubernetesv1.GroupMapping{TeamId: team, Groups: groups}
}

func TestKubernetesTypeRegistered(t *testing.T) {
	ty, ok := connector.Lookup("kubernetes")
	require.True(t, ok)
	assert.Equal(t, connector.CategoryContainers, ty.Category)
	assert.Equal(t, "L2", ty.Level)
	kinds := []connector.Kind{connector.KindHTTP, connector.KindStream}
	assert.Equal(t, kinds, ty.Kinds)
	assert.Equal(t, kinds, ty.Recorded)
	assert.Equal(t, connector.RecordQuerylog, ty.RecordFormat)
	assert.Equal(t, []connector.CredentialKind{connector.CredentialKubeconfig}, ty.Credentials)
	assert.Equal(t, []string{"kubernetes.connect", "kubernetes.exec", "kubernetes.shell"}, ty.Actions, "connect first: callers use Actions[0]")
	assert.True(t, ty.PrimaryCheck, "the check reads the primary credential")
	assert.False(t, ty.ReadonlyPrimary)
	assert.False(t, ty.AgentPrimary)
	assert.IsType(t, &kubernetesv1.Config{}, ty.NewConfig())
}

func TestKubernetesValidate(t *testing.T) {
	c := &kubernetesv1.Config{}
	require.NoError(t, Validate(c))
	assert.Equal(t, ModeInCluster, c.GetMode(), "the default mode")

	team := uuid.NewString()
	many := func(n int) []*kubernetesv1.GroupMapping {
		out := make([]*kubernetesv1.GroupMapping, n)
		for i := range out {
			out[i] = mapping(AllTeams, "devs")
		}
		return out
	}
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "g"
		}
		return out
	}
	long := "https://k8s.example.test/" + strings.Repeat("a", 2048-len("https://k8s.example.test/"))
	ca, _ := testPair(t)
	for name, c := range map[string]*kubernetesv1.Config{
		"own ca":           {Mode: ModeKubeconfig, Server: "https://k8s.example.test", CaPem: string(ca)},
		"plain":            kubeconfigMode("https://k8s.example.test"),
		"port and path":    kubeconfigMode("https://k8s.example.test:6443/clusters/a"),
		"ip v6":            kubeconfigMode("https://[::1]:6443"),
		"2048 bytes":       kubeconfigMode(long),
		"slug":             {Slug: "prod-1"},
		"64 entries":       {GroupMap: many(64)},
		"32 groups":        {GroupMap: []*kubernetesv1.GroupMapping{mapping(team, names(32)...)}},
		"253 characters":   {GroupMap: []*kubernetesv1.GroupMapping{mapping(team, strings.Repeat("é", 253))}},
		"space in a name":  {GroupMap: []*kubernetesv1.GroupMapping{mapping(AllTeams, "data team")}},
		"allowed system":   {GroupMap: []*kubernetesv1.GroupMapping{mapping(AllTeams, "system:test-group")}, AllowSystemGroups: true},
		"system elsewhere": {GroupMap: []*kubernetesv1.GroupMapping{mapping(AllTeams, "my-system:group")}},
	} {
		assert.NoError(t, Validate(c), name)
	}

	group := func(team string, groups ...string) *kubernetesv1.Config {
		return &kubernetesv1.Config{GroupMap: []*kubernetesv1.GroupMapping{mapping(team, groups...)}}
	}
	for name, tc := range map[string]struct {
		cfg  *kubernetesv1.Config
		want string
	}{
		"unknown mode":            {&kubernetesv1.Config{Mode: "other"}, "unknown mode"},
		"server in cluster":       {&kubernetesv1.Config{Server: "https://k8s.example.test"}, "server is set by the cluster in in_cluster mode"},
		"ca in cluster":           {&kubernetesv1.Config{CaPem: "x"}, "server is set by the cluster in in_cluster mode"},
		"no server":               {kubeconfigMode(""), "server is required"},
		"http":                    {kubeconfigMode("http://k8s.example.test"), "server must be an https URL"},
		"no host":                 {kubeconfigMode("https://"), "server must be an https URL"},
		"userinfo":                {kubeconfigMode("https://u:p@k8s.example.test"), "server must be an https URL"},
		"query":                   {kubeconfigMode("https://k8s.example.test?a=1"), "server must be an https URL"},
		"fragment":                {kubeconfigMode("https://k8s.example.test#a"), "server must be an https URL"},
		"port 0":                  {kubeconfigMode("https://k8s.example.test:0"), "server must be an https URL"},
		"port too high":           {kubeconfigMode("https://k8s.example.test:70000"), "server must be an https URL"},
		"2049 bytes":              {kubeconfigMode(long + "a"), "server must be an https URL"},
		"ca is no certificate":    {&kubernetesv1.Config{Mode: ModeKubeconfig, Server: "https://k8s.example.test", CaPem: "junk"}, "ca_pem"},
		"ca too long":             {&kubernetesv1.Config{Mode: ModeKubeconfig, Server: "https://k8s.example.test", CaPem: strings.Repeat("a", 16385)}, "ca_pem"},
		"team id":                 {group("x", "devs"), "team_id"},
		"team id upper case":      {group(strings.ToUpper("0195f3a0-0000-7000-8000-00000000000a"), "devs"), "team_id"},
		"65 entries":              {&kubernetesv1.Config{GroupMap: many(65)}, "group_map"},
		"no groups":               {group(team), "1 to 32 groups"},
		"33 groups":               {group(team, names(33)...), "1 to 32 groups"},
		"empty group":             {group(team, ""), "printable"},
		"254 characters":          {group(team, strings.Repeat("a", 254)), "printable"},
		"control character":       {group(team, "a\nb"), "printable"},
		"space before":            {group(team, " system:test-group"), "printable"},
		"space after":             {group(team, "devs "), "printable"},
		"system group":            {group(team, "system:test-group"), "is a system group"},
		"slug":                    {&kubernetesv1.Config{Slug: "Prod_1"}, "slug must be a DNS label"},
		"system group, everybody": {group(AllTeams, "devs", "system:test-group"), "group system:test-group is a system group; enable allow_system_groups"},
	} {
		assert.ErrorContains(t, Validate(tc.cfg), tc.want, name)
	}
	assert.Error(t, Validate(wrapperspb.String("x")))
}

func TestKubernetesCloudModes(t *testing.T) {
	for _, m := range []string{ModeEKS, ModeGKE, ModeAKS} {
		err := Validate(&kubernetesv1.Config{Mode: m})
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, m)
		assert.ErrorContains(t, err, "mode "+m+" requires a cloud connector (not available yet)")
	}
}

func TestKubernetesEndpoint(t *testing.T) {
	ty, _ := connector.Lookup("kubernetes")
	for name, tc := range map[string]struct {
		cfg  *kubernetesv1.Config
		host string
		port uint16
	}{
		"in cluster":   {&kubernetesv1.Config{Mode: ModeInCluster}, "kubernetes.default.svc", 443},
		"default port": {kubeconfigMode("https://api.k8s.example.test"), "api.k8s.example.test", 443},
		"own port":     {kubeconfigMode("https://api.k8s.example.test:6443/p"), "api.k8s.example.test", 6443},
	} {
		ep := ty.Endpoint(tc.cfg)
		assert.Equal(t, tc.host, ep.Host, name)
		assert.Equal(t, []connector.PortRange{{Port: tc.port}}, ep.Ports, name)
	}
}

func TestGroups(t *testing.T) {
	t1, t2 := uuid.New(), uuid.New()
	cfg := &kubernetesv1.Config{GroupMap: []*kubernetesv1.GroupMapping{
		mapping(AllTeams, "devs"),
		mapping(t1.String(), "ops", "devs"),
		mapping(t2.String(), "admins"),
	}}
	got, err := Groups(cfg, []uuid.UUID{t1})
	require.NoError(t, err)
	assert.Equal(t, []string{"devs", "ops"}, got, "sorted, once")
	got, err = Groups(cfg, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"devs"}, got, "a team of the map the user is not in gives nothing")
	got, err = Groups(cfg, []uuid.UUID{uuid.New()})
	require.NoError(t, err)
	assert.Equal(t, []string{"devs"}, got)
	got, err = Groups(&kubernetesv1.Config{}, []uuid.UUID{t1})
	require.NoError(t, err)
	assert.Empty(t, got)

	// A config that never passed Validate gives no identity it should not.
	bad := &kubernetesv1.Config{GroupMap: []*kubernetesv1.GroupMapping{mapping(t1.String(), "system:test-group")}}
	_, err = Groups(bad, []uuid.UUID{t1})
	assert.ErrorContains(t, err, "is a system group")
	bad.AllowSystemGroups = true
	got, err = Groups(bad, []uuid.UUID{t1})
	require.NoError(t, err, "control: allowed")
	assert.Equal(t, []string{"system:test-group"}, got)
	_, err = Groups(&kubernetesv1.Config{GroupMap: []*kubernetesv1.GroupMapping{mapping(AllTeams, " system:test-group")}}, nil)
	assert.ErrorContains(t, err, "printable")
}
