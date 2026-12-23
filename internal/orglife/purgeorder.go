package orglife

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// clearTriggers are the functions of triggers on a deletion that let every row go,
// each with the table that it clears before ("" for none). A table with a trigger
// of any other function may refuse to give up its rows, such as a signed review.
var clearTriggers = map[string]string{
	"access_binding_drop_member": "access_binding",
	"access_binding_drop_team":   "access_binding",
	"werbot_notify_org_changed":  "",
}

// unpurged are the tables with an org_id that are not in PurgeOrder.
var unpurged = map[string]string{
	"oauth_signing_key": "a key of the installation that the key store of the organization may seal. Its foreign key refuses only the row of the organization, " +
		"when the keys that open it are gone already: whoever starts a purge asks for it before",
}

// PurgeOrder returns the tables with rows of organizations, those of modules too,
// in the order in which the rows of one organization can go: children before their
// parents. batches are the tables to empty. last are those that may refuse while
// the organization is there, and what they hang on: they go with its row. It fails
// when the catalog shows anything that would stop a purge half way. That a trigger
// in last refuses still, or a check a cleared column, it does not show.
func PurgeOrder(ctx context.Context, tx pgx.Tx) (batches, last []string, err error) {
	g, err := readPurgeGraph(ctx, tx)
	if err != nil {
		return nil, nil, fmt.Errorf("orglife: purge order: %w", err)
	}
	order, err := g.order()
	if err != nil {
		return nil, nil, err
	}
	kept := reach(g.after, g.refusing...)
	for _, table := range order {
		if _, owned := g.owned[table]; !owned {
			continue
		}
		if kept[table] > 0 {
			last = append(last, table)
		} else {
			batches = append(batches, table)
		}
	}
	if table, why := g.stop(batches, last); why != "" {
		return nil, nil, fmt.Errorf("orglife: purge order: nobody decided how the rows of %s go: %s", table, why)
	}
	return batches, last, nil
}

// order returns all tables, each before those that go after it.
func (g *purgeGraph) order() ([]string, error) {
	var out []string
	left := maps.Clone(g.after)
	for len(left) > 0 {
		waiting := map[string]bool{}
		for _, tables := range left {
			for _, t := range tables {
				waiting[t] = true
			}
		}
		done := len(out)
		for _, t := range slices.Sorted(maps.Keys(left)) {
			if !waiting[t] {
				out = append(out, t)
				delete(left, t)
			}
		}
		if len(out) == done {
			// the cycle and what it references
			return nil, fmt.Errorf("orglife: fk cycle: %s", strings.Join(slices.Sorted(maps.Keys(left)), ", "))
		}
	}
	return out, nil
}

// stop returns a table whose rows would stop a purge or outlive it, and why: a
// batch that werbot_system cannot delete, a table of last that no foreign key
// deletes with the organization, or what stoppedBy finds.
func (g *purgeGraph) stop(batches, last []string) (table, why string) {
	for _, t := range batches {
		if !g.owned[t] {
			return t, "werbot_system cannot delete them all"
		}
	}
	withOrg := reach(g.cascades, "organization")
	for _, t := range last {
		if withOrg[t] == 0 {
			return t, "they stay when the organization goes"
		}
	}
	if k := g.stoppedBy(batches, last, withOrg); k != nil {
		return k.child, "they stop those of " + k.parent
	}
	return "", ""
}

// stoppedBy returns a foreign key that refuses to let rows go, because the rows that
// name them are still there: no batch deletes them before. In the last statement
// PostgreSQL deletes and checks step by step from the row of the organization, with
// RESTRICT and NO ACTION alike, and the check of a parent comes one step after its
// deletion. So a child of last must go at least as early as its parent; withOrg has
// the step of each table.
func (g *purgeGraph) stoppedBy(batches, last []string, withOrg map[string]int) *purgeKey {
	going := reach(g.cascades, slices.Concat(batches, last, []string{"organization"})...)
	for _, k := range g.keys {
		before := slices.Contains(batches, k.child) || unpurged[k.child] != "" && k.parent == "organization"
		together := slices.Contains(last, k.child) && withOrg[k.child] <= withOrg[k.parent]
		if k.stops && going[k.parent] > 0 && !before && !together {
			return &k
		}
	}
	return nil
}
