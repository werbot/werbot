package gateway

import (
	"cmp"
	"slices"

	"github.com/google/uuid"
)

// windowShare is what a person holds: at the start of a pass as in hotLocked, with what drains by
// then; the pass subtracts what it takes. holders are places in the list of the pass, the sorted
// channels and then the sorted connections.
type windowShare struct {
	held    int64
	holders []int
}

// windowShares is the order in which a pass takes holders: the next one is always of the person
// who holds most at that moment and has one left.
type windowShares map[uuid.UUID]*windowShare

func newWindowShares(perPerson map[uuid.UUID]int64) windowShares {
	s := make(windowShares, len(perPerson))
	for person, held := range perPerson {
		s[person] = &windowShare{held: held}
	}
	return s
}

// add puts holder i of person behind those that person has.
func (s windowShares) add(person uuid.UUID, i int) {
	s[person].holders = append(s[person].holders, i)
}

// all takes one holder after the other: the first of the person with the largest share, of equal
// shares the one that is first in the list. Meanwhile only the share of that person may shrink.
func (s windowShares) all(yield func(i int) bool) {
	var people []*windowShare // those with a holder left, the largest share first
	for _, p := range s {
		if len(p.holders) > 0 {
			people = append(people, p)
		}
	}
	order := func(a, c *windowShare) int {
		return cmp.Or(cmp.Compare(c.held, a.held), cmp.Compare(a.holders[0], c.holders[0]))
	}
	slices.SortFunc(people, order)
	for len(people) > 0 && yield(people[0].holders[0]) {
		who, rest := people[0], people[1:]
		if who.holders = who.holders[1:]; len(who.holders) == 0 {
			people = rest
			continue
		}
		at, _ := slices.BinarySearchFunc(rest, who, order)
		copy(people, rest[:at])
		people[at] = who
	}
}
