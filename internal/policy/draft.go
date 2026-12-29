package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/rpcid"
	"github.com/werbot/werbot/sdk"
)

// Draft kinds: the snapshot objects a draft adds, replaces or deletes (the sdk's).
const (
	DraftCustomPolicy  = sdk.PolicyDraftCustom
	DraftCommandRule   = sdk.PolicyDraftCommandRule
	DraftMFARule       = sdk.PolicyDraftMFARule
	DraftResourceRules = sdk.PolicyDraftResourceRules
	DraftBinding       = sdk.PolicyDraftBinding
)

// Limits of ApplyDrafts.
const (
	MaxDrafts    = 20
	MaxDraftSpec = 64 << 10 // bytes of a Spec
)

// Draft changes one object of a snapshot. An ID of the snapshot is replaced
// (removed with Delete), another ID adds a new object; the ID of
// resource_rules is the resource. Spec is the protojson of the create
// request of the kind (CreateCustomPolicyRequest, CreateCommandRuleRequest,
// CreateMFARuleRequest, SetResourceRulesRequest, CreateBindingRequest),
// checked as its create RPC checks it; Delete ignores Spec.
type Draft struct {
	Kind   string
	ID     uuid.UUID
	Delete bool
	Spec   json.RawMessage
}

// draftKinds apply a draft of each kind to a snapshot copy.
var draftKinds = map[string]func(*Snapshot, Draft) error{
	DraftCustomPolicy:  applyCustomPolicy,
	DraftCommandRule:   applyCommandRule,
	DraftMFARule:       applyMFARule,
	DraftResourceRules: applyResourceRules,
	DraftBinding:       applyBinding,
}

// ApplyDrafts returns s with drafts applied in order. It is pure: s is never
// modified (the changed lists are copies; the rest is shared, read-only).
// Selectors expand over s.Resources. Every error is ErrInvalidArgument
// prefixed with "draft <n>: "; no draft is ever skipped.
func ApplyDrafts(s Snapshot, drafts []Draft) (Snapshot, error) {
	if len(drafts) < 1 || len(drafts) > MaxDrafts {
		return Snapshot{}, invalid("drafts must contain 1 to %d items", MaxDrafts)
	}
	s.Bindings, s.Rules, s.CommandRules = slices.Clone(s.Bindings), slices.Clone(s.Rules), slices.Clone(s.CommandRules)
	s.CustomPolicies, s.MFARules = slices.Clone(s.CustomPolicies), slices.Clone(s.MFARules)
	for i, d := range drafts {
		if err := applyDraft(&s, d); err != nil {
			return Snapshot{}, fmt.Errorf("draft %d: %w", i+1, err)
		}
	}
	return s, nil
}

func applyDraft(s *Snapshot, d Draft) error {
	apply, ok := draftKinds[d.Kind]
	switch {
	case !ok:
		return fmt.Errorf("unknown kind %q: %w", d.Kind, apperr.ErrInvalidArgument)
	case d.ID == uuid.Nil:
		return invalid("id is required")
	case len(d.Spec) > MaxDraftSpec:
		return invalid("spec must have at most %d bytes", MaxDraftSpec)
	}
	return apply(s, d)
}

// parseSpec reads spec into m as protojson, unknown fields refused, and
// checks the protovalidate rules of m.
func parseSpec(spec json.RawMessage, m proto.Message) error {
	if err := protojson.Unmarshal(spec, m); err != nil {
		return fmt.Errorf("%w: spec: %w", apperr.ErrInvalidArgument, err)
	}
	if err := protovalidate.Validate(m); err != nil {
		return fmt.Errorf("%w: %w", apperr.ErrInvalidArgument, err)
	}
	return nil
}

// knownResources refuses ids that are not resources of s, as checkRefs
// refuses resources of another organization.
func knownResources(s Snapshot, ids []uuid.UUID) error {
	for _, id := range ids {
		if !slices.ContainsFunc(s.Resources, func(r SnapshotResource) bool { return r.ID == id }) {
			return invalid("resource is not in organization")
		}
	}
	return nil
}

// IDs of the snapshot objects a draft names.
func commandRuleID(r SnapshotCommandRule) uuid.UUID { return r.ID }
func mfaRuleID(r SnapshotMFARule) uuid.UUID         { return r.ID }
func bindingID(b SnapshotBinding) uuid.UUID         { return b.ID }

// put replaces the item of items with the ID of d by v, or appends v; with
// d.Delete it removes that item instead, which must exist.
func put[T any](items []T, id func(T) uuid.UUID, d Draft, v T) ([]T, error) {
	i := slices.IndexFunc(items, func(x T) bool { return id(x) == d.ID })
	switch {
	case d.Delete && i < 0:
		return nil, fmt.Errorf("%s %s not found: %w", d.Kind, d.ID, apperr.ErrInvalidArgument)
	case d.Delete:
		return slices.Delete(items, i, i+1), nil
	case i < 0:
		return append(items, v), nil
	}
	items[i] = v
	return items, nil
}

// applyCustomPolicy checks the policy as UpdateCustomPolicy does; a disabled
// one leaves the snapshot, which holds the enabled policies only.
func applyCustomPolicy(s *Snapshot, d Draft) (err error) {
	id := func(p SnapshotCustomPolicy) uuid.UUID { return p.ID }
	if d.Delete {
		s.CustomPolicies, err = put(s.CustomPolicies, id, d, SnapshotCustomPolicy{})
		return err
	}
	var m werbotv1.CreateCustomPolicyRequest
	if err := parseSpec(d.Spec, &m); err != nil {
		return err
	}
	in := CustomPolicyInput{Name: m.GetName(), Cedar: m.GetCedar(), Enabled: m.GetEnabled()}
	stored := slices.Contains(s.CustomPolicies, SnapshotCustomPolicy{ID: d.ID, Cedar: in.Cedar})
	if err := in.validate(); err != nil && (in.Enabled || !stored || !errors.Is(err, errCustomTooLarge)) {
		return err
	}
	if !in.Enabled {
		s.CustomPolicies = slices.DeleteFunc(s.CustomPolicies, func(p SnapshotCustomPolicy) bool { return p.ID == d.ID })
		return nil
	}
	if err := customRoom(s.CustomPolicies, d.ID, in.Cedar); err != nil {
		return fmt.Errorf("%w: %w", apperr.ErrInvalidArgument, err)
	}
	s.CustomPolicies, err = put(s.CustomPolicies, id, d, SnapshotCustomPolicy{ID: d.ID, Cedar: in.Cedar})
	return err
}

func applyCommandRule(s *Snapshot, d Draft) (err error) {
	var r SnapshotCommandRule
	if !d.Delete {
		var m werbotv1.CreateCommandRuleRequest
		if err := parseSpec(d.Spec, &m); err != nil {
			return err
		}
		in, err := commandRuleFromProto(m.GetName(), m.GetSubjects(), m.GetResourceSelector(), m.GetClasses(), m.GetEffect(), m.GetMessage())
		if err == nil {
			err = in.validate()
		}
		if err != nil {
			return err
		}
		if err := knownResources(*s, in.Selector.ResourceIDs); err != nil {
			return err
		}
		r = SnapshotCommandRule{ID: d.ID, Subjects: in.Subjects, ResourceIDs: ExpandSelector(s.Resources, in.Selector),
			Classes: in.Classes, Effect: in.Effect, Message: in.Message}
	}
	s.CommandRules, err = put(s.CommandRules, commandRuleID, d, r)
	return err
}

func applyMFARule(s *Snapshot, d Draft) (err error) {
	var r SnapshotMFARule
	if !d.Delete {
		var m werbotv1.CreateMFARuleRequest
		if err := parseSpec(d.Spec, &m); err != nil {
			return err
		}
		in, err := mfaRuleFromProto(m.GetName(), m.GetSubjects(), m.GetResourceSelector(), m.GetMaxAge(), m.GetStrength())
		if err == nil {
			err = in.validate()
		}
		if err != nil {
			return err
		}
		if err := knownResources(*s, in.Selector.ResourceIDs); err != nil {
			return err
		}
		r = SnapshotMFARule{ID: d.ID, Subjects: in.Subjects, ResourceIDs: ExpandSelector(s.Resources, in.Selector),
			MaxAgeSeconds: int64(in.MaxAge / time.Second), Strength: in.Strength}
	}
	s.MFARules, err = put(s.MFARules, mfaRuleID, d, r)
	return err
}

// applyResourceRules replaces the rules of the resource d.ID of s, checked
// as SetResourceRules checks them; Delete clears them.
func applyResourceRules(s *Snapshot, d Draft) error {
	if !slices.ContainsFunc(s.Resources, func(r SnapshotResource) bool { return r.ID == d.ID }) {
		return fmt.Errorf("%s %s not found: %w", d.Kind, d.ID, apperr.ErrInvalidArgument)
	}
	r := ResourceRules{ResourceID: d.ID}
	if !d.Delete {
		var m werbotv1.SetResourceRulesRequest
		if err := parseSpec(d.Spec, &m); err != nil {
			return err
		}
		if m.GetResourceId() != "" && m.GetResourceId() != d.ID.String() {
			return invalid("resource_id must be empty or the draft id")
		}
		var err error
		if r, err = resourceRulesFromProto(d.ID, &m); err != nil {
			return err
		}
		if r, err = normalize(r); err != nil {
			return err
		}
	}
	s.Rules = append(slices.DeleteFunc(s.Rules, func(x ResourceRules) bool { return x.ResourceID == d.ID }), r)
	return nil
}

// applyBinding expands the binding as the snapshot does (ExpandBindings) and
// checks its subject type and ports as Compile does.
func applyBinding(s *Snapshot, d Draft) (err error) {
	var sb SnapshotBinding
	if !d.Delete {
		var m werbotv1.CreateBindingRequest
		if err := parseSpec(d.Spec, &m); err != nil {
			return err
		}
		b, err := bindingFromProto(d.ID, &m)
		if err == nil && b.ResourceID != nil {
			err = knownResources(*s, []uuid.UUID{*b.ResourceID})
		}
		if err != nil {
			return err
		}
		sb = ExpandBindings(s.Resources, []Binding{b})[0]
		if err := writeBinding(&strings.Builder{}, sb, ""); err != nil {
			return fmt.Errorf("%w: %w", apperr.ErrInvalidArgument, err)
		}
	}
	s.Bindings, err = put(s.Bindings, bindingID, d, sb)
	return err
}

// bindingFromProto is binding id of m: exactly one of a resource and a label selector.
func bindingFromProto(id uuid.UUID, m *werbotv1.CreateBindingRequest) (Binding, error) {
	b := Binding{ID: id, SubjectType: m.GetSubjectType(), LabelSelector: m.GetLabelSelector()}
	var err error
	if b.SubjectID, err = rpcid.One(m.GetSubjectId()); err != nil {
		return b, err
	}
	if b.ResourceID, err = rpcid.Optional(m.GetResourceId()); err != nil {
		return b, err
	}
	if b.Ports, err = connector.PortsFromProto(m.GetPorts()); err != nil {
		return b, invalid("%v", err)
	}
	if (b.ResourceID != nil) == (len(b.LabelSelector) > 0) {
		return b, invalid("set exactly one of resource and label selector")
	}
	if len(b.LabelSelector) > maxSelectorLabels {
		return b, invalid("at most %d selector labels", maxSelectorLabels)
	}
	return b, nil
}
