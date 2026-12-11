package policy

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
)

var (
	draftProd   = uuid.MustParse("019a0000-0000-7000-8000-0000000000a1")
	draftDev    = uuid.MustParse("019a0000-0000-7000-8000-0000000000a2")
	draftPolicy = uuid.MustParse("019a0000-0000-7000-8000-0000000000a3")
	draftRule   = uuid.MustParse("019a0000-0000-7000-8000-0000000000a4")
	draftBind   = uuid.MustParse("019a0000-0000-7000-8000-0000000000a5")
	draftMFA    = uuid.MustParse("019a0000-0000-7000-8000-0000000000a6")
)

const forbidAll = `forbid (principal, action, resource);`

// draftSnap is two resources (env prod and dev) with a custom policy, a
// command rule, an MFA rule, a binding and rules on prod; every call builds
// an equal value.
func draftSnap() Snapshot {
	return Snapshot{
		Resources: []SnapshotResource{
			{ID: draftProd, Name: "prod", Type: "ssh", Labels: map[string]string{"env": "prod"}},
			{ID: draftDev, Name: "dev", Type: "ssh", Labels: map[string]string{"env": "dev"}},
		},
		Bindings: []SnapshotBinding{{ID: draftBind, SubjectType: "user", SubjectID: userID, ResourceIDs: []uuid.UUID{draftProd}}},
		Rules: []ResourceRules{{ResourceID: draftProd,
			Networks: []NetworkRule{{CIDR: netip.MustParsePrefix("192.0.2.0/24"), Effect: EffectDeny}}}},
		CommandRules: []SnapshotCommandRule{{ID: draftRule, Subjects: Subjects{AllUsers: true}, ResourceIDs: []uuid.UUID{draftDev},
			Classes: []string{"write"}, Effect: "deny"}},
		CustomPolicies: []SnapshotCustomPolicy{{ID: draftPolicy, Cedar: forbidAll}},
		MFARules: []SnapshotMFARule{{ID: draftMFA, Subjects: Subjects{AllUsers: true}, ResourceIDs: []uuid.UUID{draftProd},
			MaxAgeSeconds: 60, Strength: "any"}},
	}
}

func spec(t *testing.T, m proto.Message) json.RawMessage {
	t.Helper()
	b, err := protojson.Marshal(m)
	require.NoError(t, err)
	return b
}

func customDraft(t *testing.T, id uuid.UUID, cedar string, enabled bool) Draft {
	t.Helper()
	return Draft{Kind: DraftCustomPolicy, ID: id, Spec: spec(t, &werbotv1.CreateCustomPolicyRequest{Name: "p", Cedar: cedar, Enabled: enabled})}
}

// applyErr applies drafts to draftSnap and returns the error, which must be InvalidArgument.
func applyErr(t *testing.T, drafts ...Draft) string {
	t.Helper()
	_, err := ApplyDrafts(draftSnap(), drafts)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	return err.Error()
}

func TestApplyDraftsCustomPolicy(t *testing.T) {
	added := uuid.New()
	got, err := ApplyDrafts(draftSnap(), []Draft{customDraft(t, added, `@message("no prod") `+forbidAll, true)})
	require.NoError(t, err)
	assert.Contains(t, got.CustomPolicies, SnapshotCustomPolicy{ID: added, Cedar: `@message("no prod") ` + forbidAll})
	assert.Len(t, got.CustomPolicies, 2)

	got, err = ApplyDrafts(draftSnap(), []Draft{customDraft(t, draftPolicy, `permit (principal, action, resource);`, true)})
	require.NoError(t, err)
	assert.Equal(t, []SnapshotCustomPolicy{{ID: draftPolicy, Cedar: `permit (principal, action, resource);`}}, got.CustomPolicies, "replaced")

	got, err = ApplyDrafts(draftSnap(), []Draft{{Kind: DraftCustomPolicy, ID: draftPolicy, Delete: true}})
	require.NoError(t, err)
	assert.Empty(t, got.CustomPolicies, "deleted")
	got, err = ApplyDrafts(draftSnap(), []Draft{customDraft(t, draftPolicy, forbidAll, false)})
	require.NoError(t, err)
	assert.Empty(t, got.CustomPolicies, "a disabled draft removes the policy")
	got, err = ApplyDrafts(draftSnap(), []Draft{customDraft(t, added, forbidAll, false)})
	require.NoError(t, err)
	assert.Equal(t, draftSnap().CustomPolicies, got.CustomPolicies, "a disabled new policy adds nothing")

	missing := uuid.New()
	assert.Contains(t, applyErr(t, Draft{Kind: DraftCustomPolicy, ID: missing, Delete: true}),
		fmt.Sprintf("draft 1: custom_policy %s not found", missing))

	// Input class "invalid Cedar": refused with the full Cedar error text, never skipped.
	for name, text := range map[string]string{"syntax": "permit (", "reserved id": `@id("x") ` + forbidAll} {
		want := ValidateCustom(text)
		require.Error(t, want, name)
		msg := applyErr(t, customDraft(t, added, text, true))
		assert.Contains(t, msg, "draft 1: ", name)
		assert.Contains(t, msg, want.Error(), name)
	}
	assert.Contains(t, applyErr(t, Draft{Kind: DraftCustomPolicy, ID: added, Spec: json.RawMessage(`{"name":"p","cedar":"` + forbidAll + `","enabled":true,"extra":1}`)}),
		`unknown field "extra"`, "unknown fields are refused")
	assert.Contains(t, applyErr(t, customDraft(t, added, "", true)), "draft 1: ", "protovalidate: empty cedar")
}

func TestApplyDraftsOtherKinds(t *testing.T) {
	id := uuid.New()
	rule := spec(t, &werbotv1.CreateCommandRuleRequest{Name: "no-rm", Subjects: &werbotv1.Subjects{AllUsers: true},
		ResourceSelector: &werbotv1.ResourceSelector{Labels: map[string]string{"env": "prod"}}, Classes: []string{"destructive"}, Effect: "deny"})
	bind := spec(t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: otherID.String(), ResourceId: draftDev.String()})
	rules := spec(t, &werbotv1.SetResourceRulesRequest{Networks: []*werbotv1.NetworkRule{{Cidr: "10.0.0.1/8", Effect: "allow"}}})
	mfa := spec(t, &werbotv1.CreateMFARuleRequest{Name: "mfa", Subjects: &werbotv1.Subjects{AllUsers: true},
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{draftDev.String()}}, MaxAge: durationpb.New(300e9), Strength: "any"})
	got, err := ApplyDrafts(draftSnap(), []Draft{{Kind: DraftCommandRule, ID: id, Spec: rule}, {Kind: DraftBinding, ID: id, Spec: bind},
		{Kind: DraftResourceRules, ID: draftDev, Spec: rules}, {Kind: DraftMFARule, ID: id, Spec: mfa}})
	require.NoError(t, err)
	assert.Contains(t, got.CommandRules, SnapshotCommandRule{ID: id, Subjects: Subjects{AllUsers: true}, ResourceIDs: []uuid.UUID{draftProd},
		Classes: []string{"destructive"}, Effect: "deny"}, "the selector expands over the snapshot resources")
	assert.Contains(t, got.Bindings, SnapshotBinding{ID: id, SubjectType: "user", SubjectID: otherID, ResourceIDs: []uuid.UUID{draftDev}, Ports: []connector.PortRange{}})
	assert.Contains(t, got.Rules, ResourceRules{ResourceID: draftDev,
		Networks: []NetworkRule{{CIDR: netip.MustParsePrefix("10.0.0.0/8"), Effect: EffectAllow}}}, "normalized")
	assert.Contains(t, got.MFARules, SnapshotMFARule{ID: id, Subjects: Subjects{AllUsers: true}, ResourceIDs: []uuid.UUID{draftDev},
		MaxAgeSeconds: 300, Strength: "any"})

	selector := spec(t, &werbotv1.CreateBindingRequest{SubjectType: "team", SubjectId: teamID.String(), LabelSelector: map[string]string{"env": "dev"}})
	got, err = ApplyDrafts(draftSnap(), []Draft{{Kind: DraftBinding, ID: draftBind, Spec: selector}, {Kind: DraftResourceRules, ID: draftProd, Delete: true},
		{Kind: DraftCommandRule, ID: draftRule, Delete: true}, {Kind: DraftMFARule, ID: draftMFA, Delete: true}})
	require.NoError(t, err)
	assert.Equal(t, []SnapshotBinding{{ID: draftBind, SubjectType: "team", SubjectID: teamID, ResourceIDs: []uuid.UUID{draftDev}, Ports: []connector.PortRange{}}},
		got.Bindings, "replaced, the selector expanded")
	assert.Equal(t, []ResourceRules{{ResourceID: draftProd}}, got.Rules, "the rules of prod cleared")
	assert.Empty(t, got.CommandRules)
	assert.Empty(t, got.MFARules)

	assert.Contains(t, applyErr(t, Draft{Kind: "x", ID: id}), `draft 1: unknown kind "x"`)
	assert.Contains(t, applyErr(t, Draft{Kind: DraftBinding, ID: id, Spec: bind}, Draft{Kind: "x", ID: id}), `draft 2: unknown kind "x"`)
	for want, d := range map[string]Draft{
		"id is required":                               {Kind: DraftBinding, Spec: bind},
		"set exactly one of resource":                  {Kind: DraftBinding, ID: id, Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: otherID.String(), ResourceId: draftDev.String(), LabelSelector: map[string]string{"env": "dev"}})},
		`unknown subject type "group"`:                 {Kind: DraftBinding, ID: id, Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: "group", SubjectId: otherID.String(), ResourceId: draftDev.String()})},
		"resource_rules " + id.String() + " not found": {Kind: DraftResourceRules, ID: id, Spec: rules},
		"resource_id must be empty":                    {Kind: DraftResourceRules, ID: draftDev, Spec: spec(t, &werbotv1.SetResourceRulesRequest{ResourceId: draftProd.String()})},
		`invalid cidr "x"`:                             {Kind: DraftResourceRules, ID: draftDev, Spec: spec(t, &werbotv1.SetResourceRulesRequest{Networks: []*werbotv1.NetworkRule{{Cidr: "x", Effect: "allow"}}})},
		"mfa rules apply to users only":                {Kind: DraftMFARule, ID: id, Spec: spec(t, &werbotv1.CreateMFARuleRequest{Name: "m", Subjects: &werbotv1.Subjects{AllAgents: true}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{draftDev.String()}}, MaxAge: durationpb.New(300e9), Strength: "any"})},
		"effect":                                       {Kind: DraftCommandRule, ID: id, Spec: spec(t, &werbotv1.CreateCommandRuleRequest{Name: "r", Subjects: &werbotv1.Subjects{AllUsers: true}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{draftDev.String()}}, Classes: []string{"write"}, Effect: "maybe"})},
		"command_rule " + id.String() + " not found":   {Kind: DraftCommandRule, ID: id, Delete: true},
		"at most 8 selector labels":                    {Kind: DraftBinding, ID: id, Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: otherID.String(), LabelSelector: map[string]string{"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "g": "1", "h": "1", "i": "1"}})},
	} {
		msg := applyErr(t, d)
		assert.Contains(t, msg, "draft 1: ", want)
		assert.Contains(t, msg, want)
	}
	assert.Contains(t, applyErr(t, Draft{Kind: DraftCommandRule, ID: id, Delete: true}), fmt.Sprintf("draft 1: command_rule %s not found", id))

	_, err = ApplyDrafts(draftSnap(), nil)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "no drafts")
	many := make([]Draft, MaxDrafts+1)
	for i := range many {
		many[i] = Draft{Kind: DraftBinding, ID: id, Spec: bind}
	}
	_, err = ApplyDrafts(draftSnap(), many)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument, "more than MaxDrafts")
	_, err = ApplyDrafts(draftSnap(), many[:MaxDrafts])
	require.NoError(t, err, "MaxDrafts drafts")
	labels := map[string]string{"a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "g": "1", "h": "1"}
	_, err = ApplyDrafts(draftSnap(), []Draft{{Kind: DraftBinding, ID: id, Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: "user",
		SubjectId: otherID.String(), LabelSelector: labels})}})
	require.NoError(t, err, "a binding of maxSelectorLabels labels")

	// Input class "resource outside the snapshot": refused as checkRefs refuses another organization's resource.
	absent := []string{uuid.NewString()}
	for _, d := range []Draft{
		{Kind: DraftCommandRule, ID: id, Spec: spec(t, &werbotv1.CreateCommandRuleRequest{Name: "r", Subjects: &werbotv1.Subjects{AllUsers: true}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: absent}, Classes: []string{"write"}, Effect: "deny"})},
		{Kind: DraftMFARule, ID: id, Spec: spec(t, &werbotv1.CreateMFARuleRequest{Name: "m", Subjects: &werbotv1.Subjects{AllUsers: true}, ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: absent}, MaxAge: durationpb.New(300e9), Strength: "any"})},
		{Kind: DraftBinding, ID: id, Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: otherID.String(), ResourceId: absent[0]})},
	} {
		assert.Contains(t, applyErr(t, d), "draft 1: invalid argument: resource is not in organization", d.Kind)
	}

	// A spec of exactly MaxDraftSpec bytes is accepted, one byte more is refused.
	sized := func(n int) Draft {
		head, tail := `{"name":"p","cedar":"`+forbidAll, `","enabled":true}`
		return Draft{Kind: DraftCustomPolicy, ID: id, Spec: json.RawMessage(head + strings.Repeat(" ", n-len(head)-len(tail)) + tail)}
	}
	require.Len(t, sized(MaxDraftSpec).Spec, MaxDraftSpec)
	_, err = ApplyDrafts(draftSnap(), []Draft{sized(MaxDraftSpec)})
	require.NoError(t, err, "a spec of MaxDraftSpec bytes")
	assert.Contains(t, applyErr(t, sized(MaxDraftSpec+1)), "draft 1: invalid argument: spec must have at most 65536 bytes")
}

// ApplyDrafts never changes its input: a draft of every kind, adding,
// replacing and deleting, leaves the snapshot equal to a fresh one.
func TestApplyDraftsPure(t *testing.T) {
	s := draftSnap()
	got, err := ApplyDrafts(s, []Draft{
		customDraft(t, draftPolicy, `permit (principal, action, resource);`, true),
		customDraft(t, uuid.New(), forbidAll, true),
		{Kind: DraftCommandRule, ID: draftRule, Delete: true},
		{Kind: DraftMFARule, ID: draftMFA, Delete: true},
		{Kind: DraftBinding, ID: draftBind, Delete: true},
		{Kind: DraftBinding, ID: uuid.New(), Spec: spec(t, &werbotv1.CreateBindingRequest{SubjectType: "user", SubjectId: otherID.String(), ResourceId: draftDev.String()})},
		{Kind: DraftResourceRules, ID: draftProd, Spec: spec(t, &werbotv1.SetResourceRulesRequest{Countries: []*werbotv1.CountryRule{{Country: "DE", Effect: "allow"}}})},
	})
	require.NoError(t, err)
	assert.NotEqual(t, draftSnap(), got)
	assert.Equal(t, draftSnap(), s)
}
