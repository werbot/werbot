package shellclass

import (
	"slices"
	"strings"
)

// AnalyzePlaceless analyzes a command whose home and working folder nobody
// knows, as in a container, and evaluates its paths on rules. A path that
// depends on them ("~" or a relative one) is not in Paths: it hits, or is
// outside, every rule of its access, whatever the globs. A path that cannot be
// computed at all does so for every rule. Either makes the analysis unresolved
// and opaque; absolute paths are evaluated as PathSet.Eval does. No host is the
// target's own: only the loopback is no egress. A path nobody can tell from the
// arguments (hidesFile) is one that cannot be computed.
func (c *Classifier) AnalyzePlaceless(command string, rules PathSet) (a Analysis, hits, outside []string) {
	c = c.counted()
	a = c.analyze(command, "", "~", pathWalk{hidden: c.hidesFile})
	unknown := map[Access]bool{AccessRead: a.Unresolved, AccessWrite: a.Unresolved}
	a.Paths = slices.DeleteFunc(a.Paths, func(r PathRef) bool {
		placed := strings.HasPrefix(r.Path, "/")
		unknown[r.Access] = unknown[r.Access] || !placed
		return !placed
	})
	hits, outside = rules.Eval(a.Paths, a.Unresolved)
	if !unknown[AccessRead] && !unknown[AccessWrite] {
		return a, hits, outside
	}
	a.Unresolved = true
	if !slices.Contains(a.Classes, Opaque) {
		a.Classes = append(a.Classes, Opaque)
		slices.Sort(a.Classes)
	}
	for _, r := range rules.rules {
		switch {
		case !unknown[r.Access] && r.Access != AccessAny:
		case r.Effect == EffectOnly:
			outside = append(outside, r.ID)
		default:
			hits = append(hits, r.ID)
		}
	}
	slices.Sort(hits)
	slices.Sort(outside)
	return a, slices.Compact(hits), slices.Compact(outside)
}
