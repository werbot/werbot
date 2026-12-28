package gateway

import (
	"maps"

	"github.com/google/uuid"
)

// windowShares is the order in which a phase of a pass takes holders: the next one is always of
// the person who holds most at that moment and has one left. A holder is its place in the sorted
// list of the phase, which stays the order of one person's holders.
type windowShares struct {
	share    map[uuid.UUID]int64 // of a person: at the start as in hotLocked, with what drains by then; the pass subtracts what it takes
	of       map[uuid.UUID][]int // the holders of a person that are left
	together bool                // nobody is over the threshold: everybody counts as one person
}

func newWindowShares(perPerson map[uuid.UUID]int64, anyHot bool) windowShares {
	return windowShares{share: maps.Clone(perPerson), of: map[uuid.UUID][]int{}, together: !anyHot}
}

// add puts holder i of person behind those that person has.
func (s windowShares) add(person uuid.UUID, i int) {
	if s.together {
		person = uuid.Nil
	}
	s.of[person] = append(s.of[person], i)
}

// all takes one holder after the other: the first of the person with the largest share, of equal
// shares the one that is first in the list. Few people are over the threshold at a time.
func (s windowShares) all(yield func(i int) bool) {
	for len(s.of) > 0 {
		who, first := uuid.Nil, -1
		for p, of := range s.of {
			if first < 0 || s.share[p] > s.share[who] || s.share[p] == s.share[who] && of[0] < first {
				who, first = p, of[0]
			}
		}
		if s.of[who] = s.of[who][1:]; len(s.of[who]) == 0 {
			delete(s.of, who)
		}
		if !yield(first) {
			return
		}
	}
}
