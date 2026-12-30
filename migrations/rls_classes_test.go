package migrations_test

import (
	"slices"
	"strings"
)

// Table classes of 00761 (Ruling tables). Every other table or partition of
// public with an org_id column is an organization table.
var (
	// rlsExempt: no row-level security; werbot_app reads, werbot_system
	// writes (river_% is written by werbot_app too). A trailing % is a prefix.
	rlsExempt = map[string]string{
		"installation":          "one row for the installation, no organization",
		"license":               "license of the installation",
		"ca_key":                "gateway tunnel CA of the installation",
		"oauth_signing_key":     "OAuth signing key of the installation; org_id names the store that seals it",
		"signing_key":           "recording manifest signing key of the installation",
		"server_instance":       "server replicas of the cluster",
		"ip_blocklist":          "IP feeds shared by every organization",
		"geoip_db":              "GeoIP database shared by every organization",
		"rate_limit":            "rate limit counters keyed before an organization is known",
		"oauth_client_metadata": "cached CIMD client documents, public data",
		"goose_db_version%":     "migration versions of the core and the modules",
		"river_%":               "River queue; the organization travels in the job args (org_id)",
	}
	systemOnly = []string{"oauth_auth_request", "oauth_device_code", "host_renew_nonce"}
	// userRLS: the user tables and their user column.
	userRLS = map[string]string{"users": "id", "user_ssh_key": "user_id", "webauthn_credential": "user_id",
		"totp_secret": "user_id", "mfa_recovery_code": "user_id"}
	secdefAllow = []string{"werbot_month_partitions", "werbot_drop_month_partition", "support_access_over"}
)

type policy struct {
	Roles []string `json:"roles"`
	Cmd   string   `json:"cmd"`
	Qual  string   `json:"qual"`
	Check string   `json:"check"`
}

var systemAll = policy{Roles: []string{"werbot_system"}, Cmd: "*", Qual: "true", Check: "true"}

// setting is the context parameter werbot.<name> as pg_get_expr prints it.
func setting(name string) string {
	return "(NULLIF(current_setting('werbot." + name + "'::text, true), ''::text))::uuid"
}

// app is a werbot_app policy for every command with expr as USING and WITH CHECK.
func app(expr string) policy {
	return policy{Roles: []string{"werbot_app"}, Cmd: "*", Qual: expr, Check: expr}
}

// classPolicies returns the policies the class of table name carries, each
// expression as pg_get_expr prints it with whitespace runs folded to one
// space (flat); nil when the table has no class with row-level security.
func classPolicies(name string, hasOrg bool) map[string]policy {
	org, user := setting("org_id"), setting("user_id")
	if col, ok := userRLS[name]; ok {
		own := "(" + col + " = " + user + ")"
		read := "(" + own + " OR (EXISTS ( SELECT 1 FROM membership m WHERE ((m.user_id = " + name + "." + col + ") AND (m.org_id = " + org + ")))))"
		return map[string]policy{"system_all": systemAll, "user_write": app(own),
			"user_read": {Roles: []string{"werbot_app"}, Cmd: "r", Qual: read}}
	}
	switch {
	case slices.Contains(systemOnly, name):
		return map[string]policy{"system_all": systemAll}
	case name == "organization":
		return map[string]policy{"system_all": systemAll, "org_self": app("(id = " + org + ")")}
	case name == "one_time_token":
		return map[string]policy{"system_all": systemAll,
			"org_isolation": app("((org_id = " + org + ") OR ((org_id IS NULL) AND (user_id = " + user + ")))")}
	case name == "membership":
		return map[string]policy{"system_all": systemAll, "org_isolation": app("(org_id = " + org + ")"),
			// what support_access_over sees
			"support_end": {Roles: []string{"werbot_owner"}, Cmd: "*", Qual: "(support_request_id IS NOT NULL)"}}
	case hasOrg:
		return map[string]policy{"system_all": systemAll, "org_isolation": app("(org_id = " + org + ")")}
	}
	return nil
}

func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

func samePolicy(a, b policy) bool {
	return slices.Equal(a.Roles, b.Roles) && a.Cmd == b.Cmd && flat(a.Qual) == b.Qual && flat(a.Check) == b.Check
}
