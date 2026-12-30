package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	kindNamespace = "e2e" // of deploy/e2e/kind/fixtures.yaml
	kindDir       = "../../deploy/e2e/kind/"
	kindChart     = "../../deploy/helm/werbot-gateway"
	kindRelease   = "werbot-gateway" // the release, and so the name of its service account
)

// kubectlBin is a kubectl of WERBOT_TEST_KUBECTL/<version>/kubectl.
type kubectlBin struct{ version, path string }

// kindAdmin is the cluster of make e2e-kind as its owner sees it: every command
// names the kubeconfig of WERBOT_TEST_KIND, never a default one.
type kindAdmin struct {
	config, server, node string
	ca                   []byte
	kubectls             []kubectlBin // oldest first
}

// startAdmin skips the test without a kind cluster and applies the fixtures.
func startAdmin(t *testing.T) *kindAdmin {
	t.Helper()
	config, bins := os.Getenv("WERBOT_TEST_KIND"), os.Getenv("WERBOT_TEST_KUBECTL")
	if config == "" || bins == "" {
		t.Skip("WERBOT_TEST_KIND and WERBOT_TEST_KUBECTL are not set (make e2e-kind)")
	}
	file, err := clientcmd.LoadFromFile(config)
	require.NoError(t, err)
	current := file.Contexts[file.CurrentContext]
	require.NotNil(t, current, "the kubeconfig of kind")
	name, found := strings.CutPrefix(file.CurrentContext, "kind-")
	require.True(t, found, "not a kind cluster: %s", file.CurrentContext)
	a := &kindAdmin{config: config, node: name + "-control-plane",
		server: file.Clusters[current.Cluster].Server, ca: file.Clusters[current.Cluster].CertificateAuthorityData}
	require.True(t, strings.HasPrefix(a.server, "https://127.0.0.1:"), "the cluster of the stand is on loopback")
	paths, err := filepath.Glob(filepath.Join(bins, "*", "kubectl"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	for _, p := range paths {
		a.kubectls = append(a.kubectls, kubectlBin{version: filepath.Base(filepath.Dir(p)), path: p})
	}
	slices.SortFunc(a.kubectls, func(x, y kubectlBin) int {
		if version.MustParseSemantic(x.version).LessThan(version.MustParseSemantic(y.version)) {
			return -1
		}
		return 1 // one directory a version
	})
	a.kubectl(t, "apply", "-f", kindDir+"fixtures.yaml")
	a.kubectl(t, "-n", kindNamespace, "wait", "--for=condition=Ready", "pod/web", "--timeout=2m")
	return a
}

// sh runs a program of the stand with its own home.
func sh(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the tools of the stand
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.Env = &out, &errOut, []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%s %s: %w: %s", filepath.Base(name), args[0], err, &errOut)
		t.Log(err)
	}
	return out.String(), err
}

// kubectl runs the newest kubectl as the owner of the cluster.
func (a *kindAdmin) kubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := sh(t, a.kubectls[len(a.kubectls)-1].path, append([]string{"--kubeconfig", a.config}, args...)...)
	require.NoError(t, err)
	return out
}

// inPod runs a shell line in the pod web.
func (a *kindAdmin) inPod(t *testing.T, line string) string {
	t.Helper()
	return a.kubectl(t, "-n", kindNamespace, "exec", "web", "--", "sh", "-c", line)
}

// helm runs the helm of PATH against the cluster.
func (a *kindAdmin) helm(t *testing.T, args ...string) (string, error) {
	t.Helper()
	bin, err := exec.LookPath("helm")
	require.NoError(t, err, "helm of make e2e-kind")
	return sh(t, bin, append(args, "--kubeconfig", a.config)...)
}

// namespace is a new namespace of this test, removed with all of it at its end.
func (a *kindAdmin) namespace(t *testing.T) string {
	t.Helper()
	ns := "werbot-" + uuid.NewString()[:8]
	a.kubectl(t, "create", "namespace", ns)
	t.Cleanup(func() {
		_, _ = a.helm(t, "uninstall", kindRelease, "-n", ns, "--ignore-not-found") // the ClusterRole has no namespace
		a.kubectl(t, "delete", "namespace", ns, "--wait=false")
	})
	return ns
}

// install installs or upgrades the chart in ns with no replicas: the stand wants
// its service account and ClusterRole, the gateway runs in the test.
func (a *kindAdmin) install(t *testing.T, ns, chart string, args ...string) (string, error) {
	t.Helper()
	return a.helm(t, append([]string{"upgrade", "--install", kindRelease, chart, "-n", ns,
		"--set", "serverURL=https://werbot.example.test", "--set", "joinToken=unused", "--set", "replicas=0"}, args...)...)
}

// token is a new token of the service account the chart made in ns.
func (a *kindAdmin) token(t *testing.T, ns string) string {
	t.Helper()
	return strings.TrimSpace(a.kubectl(t, "-n", ns, "create", "token", kindRelease, "--duration=2h"))
}
