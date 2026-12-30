package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

func (h *kubeHarness) login() error { return h.run("kube", "login", "prod") }

func (h *kubeHarness) write(t *testing.T, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(h.config, []byte(content), 0o600))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // a file of the test
	require.NoError(t, err)
	return string(raw)
}

// exec is the user entry kube login writes, indented as in the file.
func (h *kubeHarness) exec(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	scalar := func(v string) string {
		out, err := yaml.Marshal(v)
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	return `  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: ` + scalar(self) + `
      args:
      - kube
      - credentials
      - --cluster
      - ` + h.clusterID + `
      env:
      - name: WERBOT_SERVER
        value: ` + h.srv.URL + `
      - name: WERBOT_HOME
        value: ` + scalar(h.home) + `
      interactiveMode: Never
`
}

func TestKubeLoginWritesContext(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, h.login())
	assert.Equal(t, `apiVersion: v1
kind: Config
current-context: werbot-prod
clusters:
- name: werbot-prod
  cluster:
    server: https://prod.apps.example.test
users:
- name: werbot-prod
`+h.exec(t)+`contexts:
- name: werbot-prod
  context:
    cluster: werbot-prod
    user: werbot-prod
`, readFile(t, h.config))
	assertMode(t, h.config, 0o600)
	assert.Contains(t, h.out.String(), "werbot-prod")
	assert.Contains(t, h.out.String(), h.config)
	assert.NoFileExists(t, h.config+".lock")
	h.saysNoToken(t, h.out.String(), h.errOut.String(), readFile(t, h.config))
}

const foreignConfig = `# my clusters
apiVersion: v1
kind: Config
preferences: {}
current-context: home # the usual one
clusters:
# the one at home
- name: home
  cluster: &home
    server: https://home.example.test:6443
    certificate-authority-data: Q0E=
    x-unknown: [1, 2]
- name: copy
  cluster: *home
users:
- name: home
  user:
    token: kept-token # mine
contexts:
- name: home
  context:
    cluster: home
    user: home
    namespace: tools
x-top:
  <<: *home
  note: |
    two
    lines
`

func TestKubeconfigKeepsForeignFields(t *testing.T) {
	h := newKubeHarness(t)
	h.write(t, foreignConfig)
	require.NoError(t, h.login())
	want := strings.NewReplacer(
		"current-context: home #", "current-context: werbot-prod #",
		"  cluster: *home\nusers:", "  cluster: *home\n- name: werbot-prod\n  cluster:\n    server: https://prod.apps.example.test\nusers:",
		"# mine\ncontexts:", "# mine\n- name: werbot-prod\n"+h.exec(t)+"contexts:",
		"    namespace: tools\n", "    namespace: tools\n- name: werbot-prod\n  context:\n    cluster: werbot-prod\n    user: werbot-prod\n",
	).Replace(foreignConfig)
	assert.Equal(t, want, readFile(t, h.config))

	// the second login keeps what the user added to its entries and replaces only them
	edited := strings.Replace(want, "    user: werbot-prod\n", "    user: werbot-prod\n    namespace: web\n", 1)
	h.write(t, edited)
	h.apps.url = "https://prod2.apps.example.test"
	require.NoError(t, h.login())
	assert.Equal(t, strings.Replace(edited, "https://prod.apps", "https://prod2.apps", 1), readFile(t, h.config))
}

// An old token or certificate beside exec would win over it and travel to the
// gateway: the user of the werbot entry is replaced whole.
func TestKubeconfigReplacesOwnUser(t *testing.T) {
	h := newKubeHarness(t)
	h.write(t, "users:\n- name: werbot-prod\n  user:\n    token: old-token\n    client-certificate-data: b2xk\n")
	require.NoError(t, h.login())
	got := readFile(t, h.config)
	assert.Contains(t, got, "users:\n- name: werbot-prod\n"+h.exec(t)+"current-context:")
	assert.NotContains(t, got, "old-token")
	assert.NotContains(t, got, "client-certificate-data")
}

// What the user set on the werbot cluster was meant for its address: it stays
// with that address and never passes to another one.
func TestKubeconfigOwnClusterAndAddress(t *testing.T) {
	h := newKubeHarness(t)
	require.NoError(t, h.login())
	bare := readFile(t, h.config)
	added := strings.Replace(bare, "    server: https://prod.apps.example.test\n", `    certificate-authority-data: Q0E=
    insecure-skip-tls-verify: true
    proxy-url: http://127.0.0.1:1
    server: https://prod.apps.example.test
    tls-server-name: other.example.test
`, 1)
	h.write(t, added)
	require.NoError(t, h.login())
	assert.Equal(t, added, readFile(t, h.config), "the same address")

	h.apps.url = "https://prod2.apps.example.test"
	require.NoError(t, h.login())
	assert.Equal(t, strings.Replace(bare, "https://prod.apps", "https://prod2.apps", 1), readFile(t, h.config), "another address")
}

// A comment behind an empty list stays beside the name of the list.
func TestKubeconfigCommentOnEmptyList(t *testing.T) {
	h := newKubeHarness(t)
	h.write(t, "clusters: [] # c\nusers: [] # u\ncontexts: null # x\n")
	require.NoError(t, h.login())
	got := readFile(t, h.config)
	for _, line := range []string{"clusters: # c\n", "users: # u\n", "contexts: # x\n"} {
		assert.Contains(t, got, line)
	}

	// a comment behind the name already: neither is written over
	h.write(t, "clusters: # name\n  [] # list\n")
	if err := h.login(); err == nil {
		assert.Contains(t, readFile(t, h.config), "# name")
		assert.Contains(t, readFile(t, h.config), "# list")
	}
}

func TestKubeconfigEmptyShapes(t *testing.T) {
	for name, content := range map[string]string{
		"empty": "", "blank": "\n\n", "nulls": "apiVersion: v1\nclusters: null\nusers:\ncontexts: []\n",
		"empty mapping": "{}\n", "json": `{"apiVersion":"v1","kind":"Config","clusters":[{"name":"a","cluster":{"server":"https://a.example.test"}}],"users":[],"contexts":[]}`,
		"crlf": "apiVersion: v1\r\n# keep\r\nkind: Config\r\n",
	} {
		h := newKubeHarness(t)
		h.write(t, content)
		require.NoError(t, h.login(), name)
		var got struct {
			Current  string `yaml:"current-context"`
			Clusters []struct{ Name string }
			Users    []struct{ Name string }
		}
		require.NoError(t, yaml.Unmarshal([]byte(readFile(t, h.config)), &got), name)
		assert.Equal(t, "werbot-prod", got.Current, name)
		assert.Equal(t, "werbot-prod", got.Clusters[len(got.Clusters)-1].Name, name)
		assert.Len(t, got.Users, 1, name)
		if name == "crlf" {
			assert.Contains(t, readFile(t, h.config), "# keep")
		}
	}
}

func TestKubeconfigRefusesUnusualFiles(t *testing.T) {
	for name, content := range map[string]string{
		"not yaml":            "users:\n- token: secret-of-the-user\n :\n\t- [",
		"not a mapping":       "- a\n- b\n",
		"a scalar":            "secret-of-the-user\n",
		"several documents":   "apiVersion: v1\n---\nkind: Config\n",
		"comments only":       "# keep me\n",
		"clusters no list":    "clusters: {}\n",
		"key twice":           "clusters: []\nclusters: []\n",
		"name twice":          "clusters:\n- name: werbot-prod\n- name: werbot-prod\n",
		"own entry shared":    "clusters:\n- &w\n  name: werbot-prod\n- *w\n",
		"own entry an alias":  "x: &w {name: werbot-prod}\nclusters:\n- *w\n",
		"list shared":         "clusters: &l []\nx: *l\n",
		"own user referenced": "users:\n- name: werbot-prod\n  user: {token: &t secret-of-the-user}\nx: *t\n",
		"own cluster not map": "clusters:\n- name: werbot-prod\n  cluster: here\n",
		// the parser quotes the name of an alias it does not know
		"undefined alias":     "users:\n- name: a\n  user:\n    token: *secret-of-the-user\n",
		"dropped with anchor": "clusters:\n- name: werbot-prod\n  cluster: {proxy-url: &p u}\n",
		"own entry anchored":  "clusters:\n- &w\n  name: werbot-prod\nx: *w\n",
		"own part anchored":   "contexts:\n- name: werbot-prod\n  context: &c {}\nx: *c\n",
		"own value anchored":  "current-context: &c home\n",
		// the YAML library loses the comment after such a block when it writes
		"cannot be kept": "current-context: a\nclusters: []\nusers: []\ncontexts: []\nnote: |+\n  secret-of-the-user\n\n# c\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := newKubeHarness(t)
			h.write(t, content)
			err := h.login()
			require.Error(t, err)
			assert.Contains(t, err.Error(), h.config)
			assert.NotContains(t, err.Error()+h.out.String()+h.errOut.String(), "secret-of-the-user")
			assert.Equal(t, content, readFile(t, h.config), "left as it was")
			assert.NoFileExists(t, h.config+".lock")
			entries, err := os.ReadDir(h.userHome)
			require.NoError(t, err)
			assert.Len(t, entries, 1, "no temporary file")
		})
	}
}

// A name from the server is one YAML string, whatever it holds; the cache file
// is named by the id.
func TestKubeconfigNameIsData(t *testing.T) {
	h := newKubeHarness(t)
	name, id := "a: b\n# ../c", uuid.NewString()
	h.resources = []*werbotv1.AccessibleResource{{Id: id, Name: name, Type: "kubernetes", Allowed: true}}
	require.NoError(t, h.run("kube", "login", name))
	var got struct {
		Current  string `yaml:"current-context"`
		Clusters []struct{ Name string }
	}
	require.NoError(t, yaml.Unmarshal([]byte(readFile(t, h.config)), &got))
	assert.Equal(t, "werbot-"+name, got.Current)
	require.Len(t, got.Clusters, 1)
	assert.Equal(t, "werbot-"+name, got.Clusters[0].Name)
	assert.FileExists(t, filepath.Join(h.dir, "kube", id+".json"))
}
