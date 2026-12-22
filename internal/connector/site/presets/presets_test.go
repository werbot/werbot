package presets

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
)

var names = []string{
	"argocd", "digitalocean", "gitea", "grafana", "grafana-oauth", "grafana-proxy", "harbor",
	"headlamp", "hetzner", "jenkins", "kibana", "netbox", "opensearch-dashboards", "pgadmin",
	"portainer", "portainer-oidc", "prometheus", "proxmox", "rancher", "rancher-oidc", "sonarqube",
}

func get(t *testing.T, name string) Preset {
	t.Helper()
	p, ok := Lookup(name)
	require.True(t, ok, name)
	return p
}

func TestCatalogNames(t *testing.T) {
	var got []string
	for _, p := range All() {
		got = append(got, p.Name)
	}
	assert.Equal(t, names, got)
	_, ok := Lookup("grafana")
	assert.True(t, ok)
	_, ok = Lookup("nope")
	assert.False(t, ok)
}

func TestCatalogModes(t *testing.T) {
	got := map[string][]string{}
	for _, p := range All() {
		got[p.SSOMode] = append(got[p.SSOMode], p.Name)
	}
	assert.Equal(t, map[string][]string{
		ModeJWT:    {"grafana", "jenkins", "kibana"},
		ModeHeader: {"gitea", "grafana-proxy", "netbox", "opensearch-dashboards", "pgadmin", "sonarqube"},
		ModeOIDC:   {"argocd", "grafana-oauth", "harbor", "portainer-oidc", "rancher-oidc"},
		ModeToken:  {"digitalocean", "headlamp", "hetzner", "portainer", "prometheus", "proxmox", "rancher"},
	}, got)
}

func TestOIDCPresetsUnavailable(t *testing.T) {
	for _, p := range All() {
		want := ""
		if p.SSOMode == ModeOIDC {
			want = "requires Werbot OIDC provider"
		}
		assert.Equal(t, want, p.Unavailable(), p.Name)
	}
}

func TestPresetValues(t *testing.T) {
	for _, n := range []string{"grafana", "grafana-proxy", "grafana-oauth"} {
		assert.Equal(t, "12.4.10 / 13.0.8 / 13.1.5 / 13.2.1", get(t, n).MinVersion, n)
	}
	pg := get(t, "pgadmin")
	assert.Equal(t, "9.18", pg.MinVersion)
	assert.Equal(t, CheckSecret, pg.Inject.HeaderCheck)
	assert.Equal(t, "X-Pgadmin-Webserver-Secret", pg.Inject.SecretHeader)
	kb := get(t, "kibana")
	assert.Equal(t, "8.2", kb.MinVersion)
	assert.Equal(t, "Elastic Platinum", kb.PaidEdition)
	assert.Equal(t, "Authorization", kb.Inject.JWTHeader)
	assert.Equal(t, "Portainer Business", get(t, "portainer-oidc").PaidEdition)

	hz := get(t, "hetzner")
	assert.Equal(t, Budget{PerHour: 3600}, hz.Budget)
	assert.Equal(t, []string{"destructive", "secrets", "opaque"}, hz.Approval)
	assert.Equal(t, "https://api.hetzner.cloud", hz.Upstream)
	assert.Equal(t, []string{"**.root_password", "**.password", "**.wss_url"}, hz.MaskJSON)
	assert.Equal(t, `werbot connect --exec ./hcloud.sh <resource>  # hcloud.sh: HCLOUD_ENDPOINT="$WERBOT_SITE_URL/v1" HCLOUD_TOKEN="$WERBOT_SITE_TOKEN" hcloud server list`, hz.LaunchHint)
	do := get(t, "digitalocean")
	assert.Equal(t, Budget{PerHour: 5000, PerMinute: 250}, do.Budget)
	assert.Equal(t, []string{"destructive", "opaque"}, do.Approval)
	assert.Equal(t, "https://api.digitalocean.com", do.Upstream)
	assert.Equal(t, `werbot connect --exec ./do.sh <resource>  # do.sh: doctl --api-url "$WERBOT_SITE_URL" --access-token "$WERBOT_SITE_TOKEN" compute droplet list`, do.LaunchHint)

	ports := map[string]uint16{
		"grafana": 3000, "grafana-proxy": 3000, "grafana-oauth": 3000, "kibana": 5601, "jenkins": 8080, "gitea": 3000,
		"sonarqube": 9000, "pgadmin": 80, "netbox": 8080, "opensearch-dashboards": 5601, "portainer": 9443,
		"portainer-oidc": 9443, "rancher": 443, "rancher-oidc": 443, "argocd": 443, "harbor": 443, "proxmox": 8006,
		"prometheus": 9090, "headlamp": 4466, "digitalocean": 443, "hetzner": 443,
	}
	for _, p := range All() {
		assert.Equal(t, ports[p.Name], p.DefaultPort, p.Name)
		category := connector.CategoryApplications
		if p.Name == "digitalocean" || p.Name == "hetzner" {
			category = connector.CategoryClouds
		}
		assert.Equal(t, string(category), p.Category, p.Name)
	}
}

// A preset that asks for approvals asks for one of a request nobody can read
// too: it could be any of the others.
func TestApprovalCoversOpaque(t *testing.T) {
	asking := 0
	for _, p := range All() {
		if len(p.Approval) > 0 {
			asking++
			assert.Contains(t, p.Approval, "opaque", p.Name)
		}
	}
	assert.Positive(t, asking)
}

func TestPresetInject(t *testing.T) {
	credentials := map[string]string{
		"kibana": "headers", "pgadmin": "headers", "portainer": "headers", "proxmox": "headers", "prometheus": "basic",
		"rancher": "api_key", "headlamp": "api_key", "digitalocean": "api_key", "hetzner": "api_key",
	}
	headers := map[string][]string{
		"kibana": {"ES-Client-Authentication"}, "pgadmin": {"X-Pgadmin-Webserver-Secret"},
		"portainer": {"X-API-KEY"}, "proxmox": {"Authorization"},
	}
	identity := map[string]map[string]string{
		"grafana-proxy":         {"X-WEBAUTH-USER": "{login}", "X-WEBAUTH-ROLE": "{role}"},
		"gitea":                 {"X-WEBAUTH-USER": "{login}"},
		"sonarqube":             {"X-Forwarded-Login": "{login}"},
		"pgadmin":               {"X-Remote-User": "{login}"},
		"netbox":                {"Remote-User": "{login}", "Remote-User-Group": "{role}"},
		"opensearch-dashboards": {"x-proxy-user": "{login}", "x-proxy-roles": "{role}"},
	}
	checks := map[string]string{
		"grafana-proxy": CheckAllowlist, "opensearch-dashboards": CheckAllowlist, "pgadmin": CheckSecret,
		"gitea": CheckNone, "sonarqube": CheckNone, "netbox": CheckNone,
	}
	grafanaRoles := []string{"Viewer", "Editor", "Admin"}
	roles := map[string]*RoleMap{
		"grafana":               {Target: "claim:role", Roles: grafanaRoles, Default: "Viewer"},
		"grafana-proxy":         {Target: "header:X-WEBAUTH-ROLE", Roles: grafanaRoles, Default: "Viewer"},
		"netbox":                {Target: "header:Remote-User-Group"},
		"opensearch-dashboards": {Target: "header:x-proxy-roles"},
	}
	strip := map[string][]string{"opensearch-dashboards": {"x-proxy-*"}, "portainer": {"X-API-KEY"}}
	for _, p := range All() {
		want := credentials[p.Name]
		if want == "" {
			want = "none"
		}
		assert.Equal(t, want, p.Inject.Credential, p.Name)
		assert.Equal(t, headers[p.Name], p.Inject.Headers, p.Name)
		assert.Equal(t, identity[p.Name], p.Inject.Identity, p.Name)
		assert.Equal(t, checks[p.Name], p.Inject.HeaderCheck, p.Name)
		assert.Equal(t, roles[p.Name], p.RoleMap, p.Name)
		assert.Equal(t, strip[p.Name], p.Strip, p.Name)
	}
}

// line renders a rule as "METHODS glob class [field=values]"; "*" is any method.
func line(r Rule) string {
	methods := strings.Join(r.Methods, ",")
	if methods == "" {
		methods = "*"
	}
	s := methods + " " + r.Glob + " " + r.Class
	if r.JSONField != "" {
		s += " " + r.JSONField + "=" + strings.Join(r.Values, ",")
	}
	return s
}

func lines(p Preset) []string {
	var out []string
	for _, r := range p.PathRules {
		out = append(out, line(r))
	}
	return out
}

func TestPresetPathRules(t *testing.T) {
	grafana := []string{
		"GET /api/live/ws read",
		"* /api/admin/** admin",
		"* /api/datasources/proxy/** admin",
		"* /api/serviceaccounts** admin",
	}
	portainer := []string{"* /api/endpoints/*/kubernetes/** admin"}
	rancher := []string{"* /v3/tokens** admin", "* /k8s/clusters/** admin"}
	want := map[string][]string{
		"grafana": grafana, "grafana-proxy": grafana, "grafana-oauth": grafana,
		"kibana": {
			"* /api/security/** admin", "* /internal/security/** admin",
			"* /s/*/api/security/** admin", "* /s/*/internal/security/** admin",
		},
		"headlamp":       {"* /clusters/** admin"},
		"portainer":      portainer,
		"portainer-oidc": portainer,
		"rancher":        rancher,
		"rancher-oidc":   rancher,
		"argocd":         {"POST /api/v1/applications/*/sync admin", "* /api/v1/account/*/token admin"},
		"jenkins":        {"* /script/** admin", "* /scriptText/** admin", "* /**/script/** admin", "* /**/scriptText/** admin", "* /manage** admin"},
		"gitea":          {"* /api/v1/admin/** admin", "* /admin/** admin", "* /-/admin/** admin"},
		"hetzner": {
			"POST /v1/servers/*/actions/{reset_password,enable_rescue,request_console} secrets",
			"DELETE /v1/** destructive",
			"POST /v1/servers/*/actions/{rebuild,reset,poweroff,change_type,change_protection,attach_iso,create_image} destructive",
			"POST /v1/firewalls/*/actions/{set_rules,apply_to_resources,remove_from_resources} destructive",
			"POST /v1/storage_boxes/*/actions/{reset_password,rollback_snapshot,update_access_settings} destructive",
		},
	}
	for _, p := range All() {
		if p.Name != "digitalocean" {
			assert.Equal(t, want[p.Name], lines(p), p.Name)
		}
	}
}

func TestDigitalOceanDefaults(t *testing.T) {
	do := get(t, "digitalocean")
	assert.Equal(t, []string{
		"GET /v2/kubernetes/clusters/*/{kubeconfig,credentials} secrets",
		"GET /v2/databases/*/users secrets",
		"GET /v2/databases/*/users/* secrets",
		"GET /v2/registries/*/docker-credentials secrets",
		"GET /v2/registry/docker-credentials secrets",
		"POST /v2/databases/*/users secrets",
		"POST /v2/databases/*/users/*/reset_auth secrets",
		"POST /v2/droplets/*/actions destructive type=rebuild,restore,password_reset",
		"DELETE /v2/droplets destructive",
		"DELETE /v2/droplets/** destructive",
		"DELETE /v2/volumes/* destructive",
		"DELETE /v2/databases/* destructive",
		"DELETE /v2/databases/*/pools/* destructive",
		"PUT,DELETE /v2/firewalls/* destructive",
		"POST,DELETE /v2/firewalls/*/rules destructive",
		"POST,DELETE /v2/account/keys destructive",
		"POST,DELETE /v2/account/keys/* destructive",
		"DELETE /v2/** destructive",
	}, lines(do))
	assert.Equal(t, []string{
		"**.password", "**.root_password", "**.client_key_data", "**.token", "**.kubeconfig",
		"**.uri", "**.auth", "**.secret_key",
	}, do.MaskJSON)
}
