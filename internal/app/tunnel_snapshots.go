package app

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/policy"
)

// tunnelSnapshots builds a pool's snapshot: the organization's compiled
// policy with its expiries and lock mode, its members with their teams, the blocklist, the SSH trust and the license grants (Org), then the
// pool's resources and secret stores by name (Pool), sorted, so equal data
// gives an equal version.
type tunnelSnapshots struct {
	s      *services
	logger *slog.Logger
}

func (t tunnelSnapshots) Org(ctx context.Context, orgID uuid.UUID) (*gatewayv1.Snapshot, error) {
	snap, err := t.s.Policy.Snapshot(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := &gatewayv1.Snapshot{}
	// A policy that does not compile denies everything (empty cedar_policies),
	// as CheckAccess does; a stale snapshot could keep revoked access.
	if ps, text, err := policy.Compile(snap); err != nil {
		t.logger.ErrorContext(ctx, "tunnel: policy does not compile, sending deny-all", "org_id", orgID, "error", err)
	} else {
		if out.EntitiesJson, err = ps.EntitiesJSON(); err != nil {
			return nil, err
		}
		out.CedarPolicies = text
		out.PathRules = pathRules(snap) // only a compiled snapshot: deny-all carries none
	}
	// Also in the deny-all snapshot: expiries, class rules, the lock and mask
	// modes and a membership change must reach the gateway.
	out.Expirations = snap.Expirations()
	out.ClassRules = classRules(snap.ClassRules)
	set, err := t.s.Identity.Settings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out.LockMode, out.MaskOutput = set.LockMode, set.MaskOutput
	members, err := t.s.Identity.OrgMembers(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out.Members = snapshotMembers(members)
	bl, err := t.s.Policy.Blocklist(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range bl {
		out.Blocklist = append(out.Blocklist, p.String())
	}
	slices.Sort(out.Blocklist)
	if err := t.sshTrust(ctx, orgID, out); err != nil {
		return nil, err
	}
	out.License = snapshotLicense(t.s.Licenses)
	return out, nil
}

// snapshotMembers are ms for the snapshot, in their order: by user id, with
// sorted teams.
func snapshotMembers(ms []identity.OrgMember) []*gatewayv1.Member {
	var out []*gatewayv1.Member
	for _, m := range ms {
		pm := &gatewayv1.Member{UserId: m.UserID.String(), TeamIds: make([]string, len(m.TeamIDs))}
		for i, id := range m.TeamIDs {
			pm.TeamIds[i] = id.String()
		}
		out = append(out, pm)
	}
	return out
}

// classRules are rs by pattern in byte order, not the database collation, so
// every server replica gives the same version.
func classRules(rs []policy.SnapshotClassRule) []*gatewayv1.ClassRule {
	out := make([]*gatewayv1.ClassRule, len(rs))
	for i, r := range rs {
		out[i] = &gatewayv1.ClassRule{Pattern: r.Pattern, Classes: r.Classes}
	}
	slices.SortFunc(out, func(a, b *gatewayv1.ClassRule) int { return strings.Compare(a.GetPattern(), b.GetPattern()) })
	return out
}

// pathRules are the path rules of snap for EvalPaths, by id in byte order.
func pathRules(snap policy.Snapshot) []*gatewayv1.PathRule {
	rs := snap.PathEvalRules()
	out := make([]*gatewayv1.PathRule, len(rs))
	for i, r := range rs {
		out[i] = &gatewayv1.PathRule{Id: r.ID, Paths: r.Globs, Access: string(r.Access), Effect: r.Effect}
	}
	return out
}

func (t tunnelSnapshots) Pool(ctx context.Context, org *gatewayv1.Snapshot, orgID, gatewayID uuid.UUID) (*gatewayv1.Snapshot, error) {
	rs, err := t.s.Inventory.ResourcesForGateway(ctx, orgID, gatewayID)
	if err != nil {
		return nil, err
	}
	out := proto.CloneOf(org)
	for _, r := range rs {
		if r.Config == nil { // type no longer registered: no gateway can serve it
			continue
		}
		cfg, err := protojson.Marshal(r.Config)
		if err != nil {
			return nil, err
		}
		res := &gatewayv1.Resource{Id: r.ID.String(), Name: r.Name, Type: r.Type, ConfigJson: cfg,
			AgentReadonlyStatus: r.AgentReadonlyStatus, ConfigVersion: r.UpdatedAt.UnixMicro()}
		if r.IdleTimeout != nil {
			res.IdleTimeout = durationpb.New(*r.IdleTimeout)
		}
		if r.MaxDuration != nil {
			res.MaxDuration = durationpb.New(*r.MaxDuration)
		}
		if r.HostKey != nil {
			res.HostKeySha256 = r.HostKey.FingerprintSHA256
		}
		out.Resources = append(out.Resources, res)
	}
	pins, err := t.s.Inventory.SnapshotToolPins(ctx, orgID, gatewayID)
	if err != nil {
		return nil, err
	}
	out.McpToolPins = wirePins(pins)
	if out.SecretStores, err = poolSecretStores(ctx, t.s.Credential, orgID, gatewayID); err != nil {
		return nil, err
	}
	return t.withParts(ctx, out, orgID, gatewayID)
}

// withParts is out with the module parts of the pool and the names of
// those that failed; a server without the module host (tests) has none.
func (t tunnelSnapshots) withParts(ctx context.Context, out *gatewayv1.Snapshot, orgID, gatewayID uuid.UUID) (*gatewayv1.Snapshot, error) {
	if t.s.modules == nil {
		return out, nil
	}
	var err error
	if out.ModuleParts, out.FailedParts, err = t.s.modules.BuildParts(ctx, orgID, gatewayID); err != nil {
		return nil, err
	}
	return out, nil
}
