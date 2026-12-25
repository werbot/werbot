package orglife

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ExportColumn is a column of a table of organizations and what an export does
// with it.
type ExportColumn struct {
	Table    string
	Name     string
	Type     string // as PostgreSQL writes it, "bytea" or "text[]"
	Exported bool
	// Members are the exported members of a JSON column with settings,
	// "<kind>.<member>". All others are left out of the row.
	Members []string
	// Undecided is true for a column that can hold a secret by its name or type
	// while no decision says what to do with it. It is not exported.
	Undecided bool
}

// with adds the decisions of core to those about the Enterprise modules.
func with[V any](modules, core map[string]V) map[string]V {
	maps.Copy(modules, core)
	return modules
}

// The exported columns of the two tables without an org_id. A new column of them
// is not exported by itself. organization is the row of the organization; users
// are its members as their administrators see them (ListMembers), without what
// belongs to the account or to the installation, and without temporary members:
// support_access_request has their names.
var (
	organizationColumns = []string{"id", "name", "created_at"}
	userColumns         = []string{"id", "email", "login", "name", "created_at"}
)

// unexportedTables stay out of an export with all their columns.
var unexportedTables = map[string]string{
	"app_login_code":    "codes that live for seconds",
	"app_session":       "sign-ins of applications",
	"cli_session":       "sign-ins of the CLI and of agents",
	"mfa_challenge":     "codes that live for minutes",
	"one_time_token":    "tokens of links and sign-ins",
	"org_key":           "the data key of the organization",
	"stream_ticket":     "tickets that open one stream",
	"user_session":      "sign-ins in the browser",
	"webauthn_ceremony": "challenges that live for minutes",
}

// unexportedNames are the names of columns that stay out of an export in every
// table, those of modules too: secrets, their hashes, the ids of the keys that
// seal them, and transaction ids, which count the work of all organizations.
var unexportedNames = regexp.MustCompile(`^((.*_)?(ciphertext|hash|key_id|xid)|wrapped|token|code|session_data|ssh_session_id)$`)

// unexportedColumns stay out of an export beside those of unexportedNames.
var unexportedColumns = with(eeUnexportedColumns, map[string]string{
	"audit_sink.last_error":  "an old one can have the address of a syslog sink with a token",
	"org_export.enc_key":     "id of the data key",
	"org_limit.set_by":       "an operator or another organization",
	"org_storage.access_key": "one half of the credential of the bucket",
	"recording.enc_key":      "id of the data key",
	"resource_health.error":  "can have the address of an MCP server with a token",

	"support_access_request.requester_email": "an address of the installation, not of the organization",
})

// suspicious are names that sound like a secret, or like an address, an error
// text or a document, which can have one inside.
var suspicious = regexp.MustCompile(`(?i)secret|passw|passphrase|pwd|token|credential|private|cipher|sealed|encrypted|error|xml|hash|sha\d|digest|hmac|nonce|salt|otp|cookie|bearer|jwt|signature|challenge|verify|apikey|authoriz|header|certificate|connection` +
	`|(^|_)(key|keys|code|codes|pin|pins|auth|seed|psk|dsn|dek|kek|pem|cert|certs|url|urls|uri|address|endpoint|issuer|webhook|link)(_|$)`)

// opaque are types that do not show what they hold.
var opaque = regexp.MustCompile(`^(bytea|json|jsonb|xml)\b`)

const (
	labels   = "labels"
	people   = "ids of users, teams and agents"
	activity = "what people and agents did"
	checked  = "its writer refuses user info, query and fragment"
	public   = "public key, certificate or signature"
	aCert    = "number or time of a certificate"
	keyStore = "name in a key store"
)

// harmlessColumns are exported although they are suspicious or opaque.
var harmlessColumns = with(eeHarmlessColumns, map[string]string{ //nolint:gosec // G101: names of columns, no credentials
	"access_binding.label_selector":        labels,
	"agent.limits":                         "numbers",
	"agent_tool_call.arguments":            activity,
	"approval.command_sha256":              "hash of the command beside it",
	"approval.label_selector":              labels,
	"approval.rule_snapshot":               "copy of the approval policy",
	"approval_plan_step.sha256":            "hash of the text beside it",
	"approval_policy.approvers":            people,
	"approval_policy.requesters":           people,
	"approval_policy.resource_selector":    labels,
	"audit_event.data":                     activity,
	"command_rule.resource_selector":       labels,
	"command_rule.subjects":                people,
	"gateway.ws_url":                       checked,
	"gateway_tls_cert.cert_pem":            public,
	"gateway_instance.cert_expires_at":     aCert,
	"gateway_instance.cert_serial":         aCert,
	"gateway_instance.prev_cert_serial":    aCert,
	"host_join_token.labels":               labels,
	"idp_oidc.claims_mapping":              claims,
	"idp_oidc.issuer":                      checked,
	"mcp_tool_pin.input_schema":            "schema of a tool as its server shows it",
	"mfa_rule.resource_selector":           labels,
	"mfa_rule.subjects":                    people,
	"org_ca.key_ref":                       keyStore,
	"org_ca.key_store":                     keyStore,
	"org_ca.next_key_ref":                  keyStore,
	"org_ca.next_key_store":                keyStore,
	"org_ca.next_public_key":               public,
	"org_ca.public_key":                    public,
	"org_export.failure_code":              "a word of a closed list or an S3 code",
	"org_export.object_key":                "place in the storage",
	"org_storage.endpoint":                 checked,
	"path_rule.resource_selector":          labels,
	"path_rule.subjects":                   people,
	"query_event.error":                    "what the database or server said, without the address and the credential",
	"recording.manifest_signature":         public,
	"resource_host_key.fingerprint_sha256": public,
	"resource_host_key.key_type":           public,
	"resource_host_key.public_key":         public,
	"resource_label.key":                   labels,
	"resource_preset.default_ports":        "numbers",
	"saml_idp_key.cert_pem":                public,
	"saml_idp_key.next_cert_pem":           public,
	"secret_store.address":                 checked,
	"secret_store.auth_method":             "name of a method",
	"secret_store.kv_mounts":               "paths and versions",
	"session.exit_code":                    "number",
	"session.output_sha256":                "hash of the output",
	"ssh_host.cert_expires_at":             aCert,
	"ssh_host.cert_serial":                 aCert,
	"ssh_host.host_key":                    public,
	"ssh_host.host_key_fingerprint":        public,
	"ssh_host.join_token_id":               "id of a row",
	"terminal_rule.resource_selector":      labels,
	"terminal_rule.subjects":               people,
	"workload_ca.cert_pem":                 public,
})

// People can leave a secret in some settings although there is another place for
// it: a token in the path or query of an address, a private key pasted together
// with the CA certificate. An export has only the origin of such an address,
// nothing of a host[:port] that has more than that, and only the certificates.
const (
	hostPort     = `substring(%s from '^((\[?([0-9A-Fa-f]{0,4}:){2,7}[0-9A-Fa-f.]{0,15}\]?|[^][/?#@:[:space:]]*)(:[0-9]{1,5})?)$')`
	origin       = `substring(%s from '^[^:/?#]+://[^/?#@]+(?=[/?#]|$)')`
	certificates = `(SELECT coalesce(string_agg(m[1], E'\n'), '') FROM regexp_matches(%s, '-----BEGIN CERTIFICATE-----[^-]*-----END CERTIFICATE-----', 'g') m)`
)

// cleanedColumns are exported through one of these expressions.
var cleanedColumns = with(eeCleanedColumns, map[string]string{
	"gateway.ssh_address":       hostPort,
	"mcp_upstream_token.issuer": origin, // named by the MCP server
	"org_setting.llm_base_url":  origin, // its writer takes any path
	"secret_store.ca_pem":       certificates,
})

// setting is a JSON column whose members depend on the kind of the row.
type setting struct {
	kind    string            // the column with the kind
	members map[string]string // the exported ones, by kind
}

// settings are the JSON columns of which only these members are exported. A kind
// or a member that is missing here is left out of the row until it is added.
var settings = with(eeSettings, map[string]setting{
	"audit_sink.config": {"kind", with(eeSinks, map[string]string{
		"webhook": "url ca_pem",
		"syslog":  "address ca_pem tls max_octets",
		"otlp":    "url ca_pem",
	})},
	"resource.config": {"type", map[string]string{
		"azure_portal":  "tenantId spEntityId acsUrl nameIdFormat attributes",
		"elasticsearch": "url caPem secretTables username agentUsername",
		"gcp_console":   "spEntityId acsUrl nameIdFormat attributes",
		"kubernetes":    "mode server caPem groupMap allowSystemGroups slug",
		"mcp":           "url authMode oauthClientId oauthScopes toolClasses trustAnnotations assertionAudience caPem",
		"mongodb":       "host port replicaSet tlsMode caPem authDb allowedDatabases secretTables username agentUsername",
		"mysql":         "host port database allowedDatabases tlsMode caPem recordParams secretTables username agentUsername",
		"postgres":      "host port database allowedDatabases sslmode caPem recordParams secretTables username agentUsername",
		"redis":         "host port tlsMode caPem username agentUsername recordValues",
		"site": "upstream caPem tlsSkipVerify slug jwt jwtClaims passAuthorization logBodies allowWebsocket preset " +
			"headerSsoAck headerSsoAllowlist roleRules",
		"ssh":    "host port login portForwarding remoteForwarding hostCertRequired agentLogin",
		"tcp":    "host ports",
		"telnet": "host port login",
		"udp":    "host ports flowIdle",
	}},
	"secret_store.auth_config": {"kind", with(eeStores, map[string]string{"vault": "role role_id mount audience"})},
})

// memberSQL is the exported value of the member s of a setting. An audience and a
// chat to broadcast to are any text: they are shortened when they look like an
// address.
var memberSQL = "CASE WHEN s.key IN ('url', 'upstream', 'server', 'assertionAudience', " + eeAddresses + ")" +
	" OR s.key IN ('audience', 'broadcast') AND s.value #>> '{}' ~ '[/?#]' THEN to_jsonb(" + fmt.Sprintf(origin, "s.value #>> '{}'") +
	") WHEN s.key IN ('address', 'host') THEN to_jsonb(" + fmt.Sprintf(hostPort, "s.value #>> '{}'") +
	") WHEN s.key IN ('ca_pem', 'caPem') THEN to_jsonb(" + fmt.Sprintf(certificates, "s.value #>> '{}'") + ") ELSE s.value END"

// exportCatalog reads the columns of every table with rows of organizations.
// A partition belongs to its parent. A month that audit retention has detached
// is about to be dropped and not a table of its own.
const exportCatalog = `SELECT t.relname::text, a.attname::text, format_type(a.atttypid, NULL)
FROM pg_class t
JOIN pg_policy p ON p.polrelid = t.oid AND p.polname = 'org_isolation'
JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE t.relnamespace = 'public'::regnamespace AND t.relkind IN ('r', 'p') AND NOT t.relispartition
  AND t.relname !~ '^(audit|query)_event_[0-9]{6}$'
ORDER BY t.relname, a.attnum`

// ExportColumns returns every column of the tables with the policy
// org_isolation, those of modules too, by table. An Undecided one needs a
// decision in this file or, for a module, in exportcolumns_ee.go.
func ExportColumns(ctx context.Context, tx pgx.Tx) ([]ExportColumn, error) {
	rows, err := tx.Query(ctx, exportCatalog)
	if err != nil {
		return nil, fmt.Errorf("orglife: export columns: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (c ExportColumn, err error) {
		err = row.Scan(&c.Table, &c.Name, &c.Type)
		c.decide()
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("orglife: export columns: %w", err)
	}
	return out, nil
}

func (c *ExportColumn) decide() {
	name := c.String()
	for kind, members := range settings[name].members {
		for m := range strings.FieldsSeq(members) {
			c.Members = append(c.Members, kind+"."+m)
		}
	}
	slices.Sort(c.Members)
	switch {
	case unexportedTables[c.Table] != "", unexportedColumns[name] != "", unexportedNames.MatchString(c.Name):
	case harmlessColumns[name] != "", cleanedColumns[name] != "", c.Members != nil:
		c.Exported = true
	default:
		c.Undecided = c.doubtful()
		c.Exported = !c.Undecided
	}
}

// doubtful is true for a column that can hold a secret by its name or type.
func (c *ExportColumn) doubtful() bool {
	return opaque.MatchString(c.Type) || suspicious.MatchString(c.Name)
}

func (c *ExportColumn) String() string { return c.Table + "." + c.Name }

// sql is the exported value of c in a row of the table t.
func (c *ExportColumn) sql() string {
	name := pgx.Identifier{c.Name}.Sanitize()
	value := "t." + name
	if clean := cleanedColumns[c.String()]; clean != "" {
		value = fmt.Sprintf(clean, value)
	}
	if c.Members != nil {
		value = "(SELECT coalesce(jsonb_object_agg(s.key, " + memberSQL + "), '{}') FROM jsonb_each(" + value + ") s WHERE t." +
			pgx.Identifier{settings[c.String()].kind}.Sanitize() + " || '.' || s.key = ANY ('{" + strings.Join(c.Members, ",") + "}'))"
	}
	return value + " AS " + name
}
