package orglife

// The decisions about the tables and settings of the Enterprise modules, which
// exportcolumns.go adds to its own. The tables are not in this repository: the
// test TestExportColumnsClassified of werbot-ee asks for a decision about each
// new column of them and finds the ones that are out of date.

var eeUnexportedColumns = map[string]string{
	"ee_cloud_abuse.email":                  "of a person who tried to sign up, not of the organization",
	"ee_cloud_abuse.ip":                     "of a person who tried to sign up, not of the organization",
	"ee_cloud_abuse.resolved_by":            "an instance admin",
	"ee_cloud_org_plan.checkout_session":    "id at the payment provider",
	"ee_cloud_org_plan.stripe_customer":     "id at the payment provider",
	"ee_cloud_org_plan.stripe_subscription": "id at the payment provider",

	"ee_idp_saml.metadata_xml":   "the document as it was pasted, with the addresses that are shortened elsewhere",
	"ee_legal_hold.waits":        "state of a job",
	"ee_ssf_stream.verify_state": "challenge that the transmitter has to send back",
}

const (
	numbers = "number"
	claims  = "claims, patterns, teams and roles"
)

var eeHarmlessColumns = map[string]string{ //nolint:gosec // G101: names of columns, no credentials
	"ee_ai_policy_draft.tokens":                     numbers,
	"ee_ai_policy_draft.validation_error":           "what the policy engine said about the draft beside it",
	"ee_ai_risk.factors":                            "names and points of a risk score",
	"ee_ai_settings.daily_token_limit":              numbers,
	"ee_ai_settings.risk_config":                    "labels and working hours",
	"ee_ai_summary.tokens":                          numbers,
	"ee_ai_summary_rule.resource_selector":          labels,
	"ee_ai_summary_rule.subjects":                   people,
	"ee_ai_usage.tokens":                            numbers,
	"ee_approval_chain.steps":                       people,
	"ee_idp_ldap.claims_mapping":                    claims,
	"ee_idp_ldap.url":                               "host and port",
	"ee_idp_saml.certs":                             public,
	"ee_idp_saml.claims_mapping":                    claims,
	"ee_idp_saml.sp_cert_pem":                       public,
	"ee_itsm_ticket.key":                            "name of a ticket",
	"ee_itsm_ticket.requirement":                    "rules of the approval policy for the ticket",
	"ee_itsm_ticket.url":                            checked,
	"ee_legal_hold_object.object_key":               "name of an object of a recording, for its owner to turn a legal hold off",
	"ee_moderation_rule.moderators":                 people,
	"ee_moderation_rule.resource_selector":          labels,
	"ee_moderation_rule.subjects":                   people,
	"ee_pii_rule.custom":                            "names and patterns of a rule",
	"ee_pii_rule.resource_selector":                 labels,
	"ee_pii_rule.subjects":                          people,
	"ee_recording_retention_rule.resource_selector": labels,
	"ee_report_run.content":                         "the report itself",
	"ee_report_run.params":                          "period and resource",
	"ee_review_campaign.reviewers":                  people,
	"ee_review_campaign.scope":                      "labels, teams and kinds of rights",
	"ee_review_campaign.sign_off":                   people,
	"ee_review_item.details":                        "names and ids of a right",
	"ee_review_run.digest":                          "hash of the decisions beside it",
	"ee_rotation.credential_id":                     "id of a row",
	"ee_rotation.last_error":                        "without the passwords and the statement",
	"ee_scim_user.attributes":                       "names and addresses of a person",
	"ee_ssf_stream.issuer":                          checked,
	"ee_ssf_stream.last_error":                      "kind of a failure, without the address",
	"ee_ssf_stream.transmitter_config_url":          "made from the issuer",
}

var eeCleanedColumns = map[string]string{
	"ee_idp_ldap.ca_pem":       certificates,
	"ee_idp_saml.metadata_url": origin,
	"ee_idp_saml.sso_url":      origin, // from the metadata
	"ee_ssf_stream.jwks_uri":   origin, // named by the transmitter
}

// eeAddresses are the settings that memberSQL shortens beside those of the core.
const eeAddresses = `'configuration_endpoint', 'endpoint', 'poll_url', 'service_url', 'vault_url', 'verification_endpoint'`

// The access_key_id of an AWS login is not here: it is one half of the
// credential, as org_storage.access_key.
var (
	eeSettings = map[string]setting{
		"ee_channel_config.config": {"kind", map[string]string{
			"slack":    "team_id app_id client_id broadcast",
			"teams":    "app_id bot_tenant_id tenant_ids service_url broadcast",
			"telegram": "mode login_client_id broadcast",
		}},
		"ee_itsm_config.config": {"system", map[string]string{
			"jira": "base_url deployment auth email cloud_id oauth_client_id issue_type service_desk_id request_type_id" +
				" approve_status deny_status reflect",
			"servicenow": "instance_url oauth_client_id reflect",
		}},
		"ee_key_store.config": {"kind", map[string]string{
			"aws_kms":  "region",
			"azure_kv": "vault_url tenant_id client_id hsm",
			"gcp_kms":  "key_ring protection_level",
			"pkcs11":   "module_path token_label",
		}},
		"ee_ssf_stream.transmitter": {"delivery", map[string]string{
			"poll": "configuration_endpoint verification_endpoint poll_url aud",
			"push": "configuration_endpoint verification_endpoint aud",
		}},
	}
	eeSinks = map[string]string{ // of audit_sink.config
		"datadog":    "site service tags",
		"elastic":    "url data_stream ca_pem",
		"qradar":     "address ca_pem max_octets tls",
		"sentinel":   "endpoint dcr_immutable_id stream tenant_id client_id auth cloud",
		"splunk_hec": "url index source sourcetype ca_pem ack",
	}
	eeStores = map[string]string{ // of secret_store.auth_config
		"aws_sm":       "region role_arn trust_anchor_arn profile_arn audience",
		"azure_kv":     "tenant_id client_id audience",
		"cyberark_ccp": "app_id",
		"conjur":       "account login",
		"delinea_ss":   "platform_url client_id username",
		"gcp_sm":       "provider service_account audience",
	}
)
