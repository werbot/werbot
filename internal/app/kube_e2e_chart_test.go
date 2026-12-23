package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/version"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// canI is whether the chart's account may do verb on the resource of group, by a
// SelfSubjectAccessReview of its own (kubectl auth can-i knows no verb with a colon).
func (k *kindStack) canI(t *testing.T, verb, group, resource string) bool {
	t.Helper()
	review := filepath.Join(t.TempDir(), "review.json")
	require.NoError(t, os.WriteFile(review, fmt.Appendf(nil, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview",`+
		`"spec":{"resourceAttributes":{"verb":%q,"group":%q,"resource":%q}}}`, verb, group, resource), 0o600))
	out := k.kubectl(t, "create", "--raw", "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", "-f", review,
		"--as=system:serviceaccount:"+k.ns+":"+kindRelease)
	return strings.Contains(out, `"allowed":true`)
}

// healthOf waits until the health of id is what want asserts.
func (k *kindStack) healthOf(t *testing.T, id uuid.UUID, want func(*assert.CollectT, *werbotv1.ResourceHealth)) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) { want(c, k.health(c, id)) }, checkWait, time.Second)
}

// warns waits until every instance of the pool has checked id as healthy with
// exactly the warnings want: the resource itself is healthy while one of them
// says so, and shows the warnings of the last check only.
func (k *kindStack) warns(t *testing.T, id uuid.UUID, want ...string) {
	t.Helper()
	type check struct {
		OK       bool
		Warnings []string
	}
	k.healthOf(t, id, func(c *assert.CollectT, h *werbotv1.ResourceHealth) {
		assert.Equal(c, werbotv1.ResourceHealth_STATE_HEALTHY, h.GetState(), h.GetError())
		assert.ElementsMatch(c, want, h.GetWarnings())
		rows, err := k.pool.Query(context.Background(), `SELECT h.ok, h.warnings FROM resource_health h
			JOIN gateway_instance i ON i.id = h.gateway_instance_id WHERE h.resource_id = $1 AND i.last_seen_at > now() - interval '45 seconds'`, id)
		require.NoError(c, err)
		checks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[check])
		require.NoError(c, err)
		require.Len(c, checks, 2) // the front and the instance of werbot connect
		for _, one := range checks {
			assert.True(c, one.OK)
			assert.ElementsMatch(c, want, one.Warnings)
		}
	})
}

// The chart's ClusterRole on this version of Kubernetes: the legacy verb below
// 1.36, constrained impersonation from it; what the resource check says of it,
// what the API server allows with it, and upgrades of the chart.
func TestKubeE2EChartRBAC(t *testing.T) {
	k := startKind(t)
	v := version.MustParseSemantic(k.checked(t, k.prod).GetVersion())
	constrained := v.AtLeast(version.MustParseSemantic("v1.36.0"))
	t.Logf("cluster %s, constrained impersonation %v", v, constrained)

	t.Run("the variant of the version", func(t *testing.T) {
		assert.Equal(t, !constrained, k.canI(t, "impersonate", "", "users"), "the legacy verb")
		assert.Equal(t, constrained, k.canI(t, "impersonate:user-info", "authentication.k8s.io", "users"), "the constrained verb")
		assert.False(t, k.canI(t, "get", "", "secrets"), "the account reads nothing")
	})
	t.Run("through the gateway", func(t *testing.T) {
		kc := k.login(t, "prod")
		k.whoami(t, kc) // with system:authenticated, which the chart does not name
		assert.Contains(t, kc.ok(t, "get", "pods", "-o", "name"), "pod/web")
		assert.Contains(t, kc.ok(t, "get", "--raw", "/api"), "APIVersions", "a URL of no resource")
		assert.Equal(t, "hello-from-web\n", kc.ok(t, "get", "--raw", "/api/v1/namespaces/e2e/services/web:80/proxy/index.html"), "services/proxy")
	})
	t.Run("a group outside resourceNames", func(t *testing.T) {
		stranger := k.cluster(t, "stranger", k.token(t, k.ns), "e2e-others")
		k.healthOf(t, stranger, func(c *assert.CollectT, h *werbotv1.ResourceHealth) {
			assert.Equal(c, werbotv1.ResourceHealth_STATE_UNHEALTHY, h.GetState())
			assert.Equal(c, "gateway cannot impersonate group e2e-others", h.GetError())
		})
		kc := k.login(t, "stranger")
		r := kc.run(t, nil, "get", "--raw", "/api")
		assert.NotZero(t, r.code)
		assert.Contains(t, r.errOut, `"e2e-others" is forbidden`, "the API server refuses the gateway, in its own words")
		assert.Contains(t, r.errOut, "cannot impersonate")
		r = kc.run(t, nil, "get", "pods")
		assert.NotZero(t, r.code)
		t.Logf("kubectl get pods says: %q", r.errOut)
	})
	t.Run("excess rights warn", func(t *testing.T) {
		binding := "excess-" + uuid.NewString()[:8]
		k.kubectl(t, "create", "clusterrolebinding", binding, "--clusterrole=cluster-admin", "--serviceaccount="+k.ns+":"+kindRelease)
		t.Cleanup(func() { k.kubectl(t, "delete", "clusterrolebinding", binding, "--ignore-not-found") })
		k.credential(t, k.prod, k.token(t, k.ns))
		want := []string{"excess:*"}
		if constrained {
			want = append(want, "legacy_impersonation")
		}
		k.warns(t, k.prod, want...)
		k.kubectl(t, "delete", "clusterrolebinding", binding)
		k.credential(t, k.prod, k.token(t, k.ns))
		k.warns(t, k.prod)
	})
	t.Run("impersonateVerbs", func(t *testing.T) {
		kc := k.login(t, "prod")
		name := "verbs-" + uuid.NewString()[:8]
		t.Cleanup(func() {
			k.kubectl(t, "-n", kindNamespace, "delete", "configmap", name+"-1", name+"-2", "--ignore-not-found")
		})
		kc.ok(t, "create", "configmap", name+"-1") // positive control: create is in the default verbs
		rules := func() string {
			return k.kubectl(t, "get", "clusterrole", k.ns+":"+kindRelease, "-o", "jsonpath={.rules}")
		}
		before := rules()
		_, err := k.install(t, k.ns, kindChart, "--reuse-values", "--set", "kubernetes.impersonateVerbs={get,list,watch}")
		require.NoError(t, err)
		if !constrained {
			assert.Equal(t, before, rules(), "the legacy verb has no verbs")
			return
		}
		assert.NotEqual(t, before, rules())
		changed := time.Now()
		var r outcome
		require.Eventually(t, func() bool { // the API server keeps a decision for a moment
			r = kc.run(t, nil, "create", "configmap", name+"-2")
			if r.code == 0 {
				k.kubectl(t, "-n", kindNamespace, "delete", "configmap", name+"-2")
			}
			return r.code != 0
		}, time.Minute, time.Second, "create without its verb passes")
		t.Logf("refused %s after the upgrade: %q", time.Since(changed).Round(time.Second), r.errOut)
		assert.Contains(t, r.errOut, "impersonate-on:user-info:create")
		kc.ok(t, "get", "pods") // a verb that stays
	})
	t.Run("upgrade from a release without the kubernetes values", k.upgradeOld)
}

// upgradeOld: helm upgrade --reuse-values keeps the values of an old release,
// which has no kubernetes block, and none of the new defaults.
func (k *kindStack) upgradeOld(t *testing.T) {
	old := t.TempDir()
	require.NoError(t, os.CopyFS(old, os.DirFS(kindChart)))
	values := filepath.Join(old, "values.yaml")
	data, err := os.ReadFile(values) //nolint:gosec // the copy made above
	require.NoError(t, err)
	without := regexp.MustCompile(`(?ms)^kubernetes:\n(^([ \t].*)?\n)+`).ReplaceAll(data, nil)
	require.NotEqual(t, string(data), string(without))
	require.NoError(t, os.WriteFile(values, without, 0o600)) //nolint:gosec // the copy made above

	ns := k.namespace(t)
	role := func() bool {
		return strings.Contains(k.kubectl(t, "get", "clusterroles", "-o", "name"), "/"+ns+":"+kindRelease+"\n")
	}
	_, err = k.install(t, ns, old)
	require.NoError(t, err)
	_, err = k.install(t, ns, kindChart, "--reuse-values")
	require.NoError(t, err, "the upgrade of a release without the values")
	assert.False(t, role(), "nothing for the cluster is made")
	_, err = k.install(t, ns, kindChart, "--reuse-values", "--set", "kubernetes.inCluster=true")
	require.ErrorContains(t, err, "kubernetes.rbac must be auto, constrained or legacy", "the defaults are not there")
	_, err = k.install(t, ns, kindChart, "--reset-then-reuse-values", "--set", "kubernetes.inCluster=true")
	require.NoError(t, err, "with the defaults of the new chart")
	assert.True(t, role())
}
