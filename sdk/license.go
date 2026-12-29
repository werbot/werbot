package sdk

import "slices"

// Feature is a license feature key.
type Feature string

// Feature keys of Werbot Enterprise.
const (
	FeatureSAML              Feature = "saml"
	FeatureLDAP              Feature = "ldap"
	FeatureSCIM              Feature = "scim"
	FeatureSSF               Feature = "ssf"
	FeatureApprovalChains    Feature = "approval_chains"
	FeatureOnCall            Feature = "oncall"
	FeatureChatOps           Feature = "chatops"
	FeatureITSM              Feature = "itsm"
	FeatureSIEM              Feature = "siem"
	FeatureCloudSecrets      Feature = "cloud_secrets"
	FeatureDynamicDBUsers    Feature = "dynamic_db_users"
	FeatureRotation          Feature = "rotation"
	FeatureModeratedSessions Feature = "moderated_sessions"
	FeaturePIIMasking        Feature = "pii_masking"
	FeatureWORM              Feature = "worm"
	FeatureKMS               Feature = "kms"
	FeatureAccessReviews     Feature = "access_reviews"
	FeatureComplianceReports Feature = "compliance_reports"
	FeaturePolicySimulation  Feature = "policy_simulation"
	FeatureAIAssistant       Feature = "ai_assistant"
	FeatureCloud             Feature = "cloud"
	FeatureMSP               Feature = "msp"
)

var features = []Feature{
	FeatureSAML, FeatureLDAP, FeatureSCIM, FeatureSSF, FeatureApprovalChains, FeatureOnCall, FeatureChatOps,
	FeatureITSM, FeatureSIEM, FeatureCloudSecrets, FeatureDynamicDBUsers, FeatureRotation, FeatureModeratedSessions,
	FeaturePIIMasking, FeatureWORM, FeatureKMS, FeatureAccessReviews, FeatureComplianceReports,
	FeaturePolicySimulation, FeatureAIAssistant, FeatureCloud, FeatureMSP,
}

// Features returns every feature key Module.Features may name.
func Features() []Feature { return slices.Clone(features) }

// Grant is what a license, or with Host.Grant one organization's plan within
// it, allows for a feature. Enforce: the feature works (its protections and
// background work run). Configure: its settings may change; false after the
// license's grace period ends, while the plan is frozen and while no plan of
// the organization is known.
type Grant struct {
	Enforce, Configure bool
	// PlanUnknown is set by Host.Grant alone: no plan of the organization is
	// known, so Enforce is the license's. Put off what ends access or deletes.
	PlanUnknown bool
}
