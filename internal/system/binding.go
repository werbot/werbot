package system

import (
	"net"
	"strconv"
	"strings"
	"time"
)

// Binding are the marks by which a server knows its database and its address. A copy
// of the database, a new cluster or another address differs in at least one of them.
// The zero Binding is the recorded one of an installation that was never confirmed.
type Binding struct {
	Cluster  string `json:"cluster,omitempty"`  // system_identifier; "": the server may not read it
	Database uint32 `json:"database,omitempty"` // OID
	Table    uint32 `json:"table,omitempty"`    // OID of installation, another one after pg_restore
	Address  string `json:"address,omitempty"`  // host[:port] of the server
}

// Mark is one mark by its name, with its value as text.
type Mark struct{ Name, Value string }

// Marks are the marks of b, always all four in the same order.
func (b Binding) Marks() []Mark {
	oid := func(n uint32) string { return strconv.FormatUint(uint64(n), 10) }
	return []Mark{{"cluster", b.Cluster}, {"database", oid(b.Database)}, {"table", oid(b.Table)}, {"address", b.Address}}
}

// Changed names the marks in which b and o differ. A cluster number that one of them
// does not have says nothing.
func (b Binding) Changed(o Binding) []string {
	var names []string
	others := o.Marks()
	for i, m := range b.Marks() {
		unread := m.Name == "cluster" && (b.Cluster == "" || o.Cluster == "")
		if m != others[i] && !unread {
			names = append(names, m.Name)
		}
	}
	return names
}

// Reasons why a server is held.
const (
	HeldChanged        = "changed"         // another database or address than the recorded one
	HeldNeverConfirmed = "never_confirmed" // only started with WERBOT_OUTBOUND=off yet
	HeldSwitchedOff    = "switched_off"    // WERBOT_OUTBOUND=off
)

// Stop is since when a server is held and the marks it saw: a start on the same ones
// goes on with Since, another copy begins its own.
type Stop struct {
	Since time.Time `json:"since"`
	Seen  Binding   `json:"seen"`
}

// marks are the two columns of installation; nil: NULL.
type marks struct {
	bound   *Binding
	stopped *Stop
}

// Standing is what the comparison of the recorded marks with those of a server says.
type Standing struct {
	Held     string // the reason, "": the server may act
	Recorded Binding
	Now      Binding
	// Changed are the marks in which they differ, unless never confirmed. When Held is "",
	// nobody has set up the installation yet, and Start records Now.
	Changed []string
	// Unconfirmed: the installation has to be confirmed, also when Held is
	// HeldSwitchedOff.
	Unconfirmed   bool
	Since         time.Time // of the stop, once Start has recorded it
	First         bool      // no marks were recorded before
	ClusterUnread bool      // the cluster number cannot be read: only the other marks count
}

// HostChanged reports whether the server has another host name than the confirmed one: the
// gateways on other hosts know it under a name that is no more.
func (s Standing) HostChanged() bool {
	return s.Recorded.Address != "" && hostOf(s.Recorded.Address) != hostOf(s.Now.Address)
}

// hostOf is address without its port.
func hostOf(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return strings.Trim(address, "[]")
}

// compare says how a server with the marks now stands to the recorded ones; off is
// WERBOT_OUTBOUND=off. Before the setup there is nothing that a copy could do once more, so
// other marks need no confirmation.
func compare(recorded *Binding, now Binding, off, setUp bool) Standing {
	s := Standing{Now: now}
	if recorded == nil && !off {
		s.Recorded, s.First = now, true
		return s
	}
	if recorded != nil {
		s.Recorded = *recorded
	}
	never := s.Recorded == Binding{}
	if !never {
		s.Changed = s.Recorded.Changed(now)
	}
	s.Unconfirmed = never || setUp && len(s.Changed) > 0
	switch {
	case off:
		s.Held = HeldSwitchedOff
	case never:
		s.Held = HeldNeverConfirmed
	case s.Unconfirmed:
		s.Held = HeldChanged
	}
	return s
}

// records reports whether a server that stands as s puts its marks in the place of the
// recorded ones: other ones before the setup, or a cluster number that was not known.
func (s Standing) records() bool {
	return s.Held == "" && (len(s.Changed) > 0 || s.Recorded.Cluster == "" && s.Now.Cluster != "")
}

// next are the marks to store at a start that stands as s, and whether they differ from
// m. at is the time of the start. The stop of another replica, with other marks, stays.
func (m marks) next(s Standing, at time.Time) (marks, bool) {
	n := m
	sameStop := m.stopped != nil && len(m.stopped.Seen.Changed(s.Now)) == 0
	switch {
	case m.bound == nil:
		n.bound = &s.Recorded
	case s.records():
		n.bound = &s.Now
	}
	switch {
	case s.Held == "" && sameStop:
		n.stopped = nil
	case s.Held != "" && !sameStop:
		n.stopped = &Stop{Since: at, Seen: s.Now}
	}
	return n, n != m
}
