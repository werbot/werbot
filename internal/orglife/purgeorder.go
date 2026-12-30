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
	"support_access_over":        "",
	"werbot_notify_org_changed":  "",
}

// unpurged are the tables that name an organization and are not in PurgeOrder.
var unpurged = map[string]string{
	"organization": "a child of the organization. Its foreign key refuses only the row of the parent: whoever starts a purge asks for the children before",
	"oauth_signing_key": "a key of the installation that the key store of the organization may seal. Its foreign key refuses only the row of the organization, " +
		"when the keys that open it are gone already: whoever starts a purge asks for it before",
}

// PurgeOrder returns the tables with rows of organizations, those of modules too,
// in the order in which the rows of one organization can go: children before their
// parents. batches are the tables to empty. last are those that may refuse while
// the organization is there, and what they hang on: they go with its row.
//
// It fails when the catalog shows a foreign key, a missing right or a policy that
// would stop a purge half way. Only tables that lose rows with an organization
// count, or that name one of them. It does not see: a trigger that refuses or skips
// the row although the organization is gone, or after an update, or on organization
// itself; a check, or a MATCH FULL, that a cleared column breaks; a rule on a table
// that no batch empties. So the purge looks for rows once more at its end.
func PurgeOrder(ctx context.Context, tx pgx.Tx) (batches, last []string, err error) {
	g, err := readPurgeGraph(ctx, tx)
	if err != nil {
		return nil, nil, fmt.Errorf("orglife: purge order: %w", err)
	}
	going := reach(g.cascades, slices.Concat([]string{"organization"}, slices.Collect(maps.Keys(g.owned)))...)
	order, err := g.order(going)
	if err != nil {
		return nil, nil, err
	}
	maps.DeleteFunc(g.refusing, func(table, _ string) bool { return going[table] == 0 || table == "organization" })
	kept := reach(g.after, slices.Collect(maps.Keys(g.refusing))...)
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
	if table, why := g.stop(going, batches, last); why != "" {
		return nil, nil, fmt.Errorf("orglife: purge order: nobody decided how the rows of %s go: %s", table, why)
	}
	return batches, last, nil
}

// order returns the tables of going, each before those that go after it. The row of
// the organization is always the last, so it is not among them.
func (g *purgeGraph) order(going map[string]int) ([]string, error) {
	var out []string
	left := maps.Clone(going)
	delete(left, "organization")
	for len(left) > 0 {
		waiting := map[string]bool{}
		for table := range left {
			for _, t := range g.after[table] {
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
// surely deletes with the organization, or what stoppedBy finds.
func (g *purgeGraph) stop(going map[string]int, batches, last []string) (table, why string) {
	for _, t := range batches {
		if !g.owned[t] {
			return t, "werbot_system cannot delete them all"
		}
	}
	surely := reach(g.surely, "organization")
	for _, t := range last {
		if surely[t] == 0 {
			var triggers []string
			for _, r := range slices.Sorted(maps.Keys(g.refusing)) {
				triggers = append(triggers, r+" ("+g.refusing[r]+")")
			}
			return t, "they stay when the organization goes, and a trigger may refuse before: " + strings.Join(triggers, ", ")
		}
	}
	if k := g.stoppedBy(going, batches, last, surely); k != nil {
		why = "they stop those of " + k.parent + " by " + k.name
		if !k.stops {
			why += " and the trigger " + k.trigger
		}
		return k.child, why
	}
	return "", ""
}

// stoppedBy returns a foreign key that refuses to let rows go, because the rows that
// name them are still there: no batch deletes them before. In the last statement
// PostgreSQL deletes and checks step by step from the row of the organization, with
// RESTRICT and NO ACTION alike, and the check of a parent comes one step after its
// deletion. So a child of last must go at least as early as its parent can. surely
// has the step in which all rows of a table are gone.
func (g *purgeGraph) stoppedBy(going map[string]int, batches, last []string, surely map[string]int) *purgeKey {
	first := reach(g.cascades, "organization")
	for _, k := range g.keys {
		before := slices.Contains(batches, k.child) && k.child != k.parent || unpurged[k.child] != "" && k.parent == "organization"
		together := slices.Contains(last, k.child) && surely[k.child] <= first[k.parent]
		if k.refuses() && going[k.parent] > 0 && !before && !together {
			return &k
		}
	}
	return nil
}
