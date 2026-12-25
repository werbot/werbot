package connector

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"
)

// kindless is a valid type without gateway sessions.
func kindless(name string) Type {
	t := valid(name)
	t.Kinds, t.Endpoint, t.Credentials = nil, nil, nil
	return t
}

func TestRegisterUnderscoreAndNoKinds(t *testing.T) {
	t.Cleanup(func() { registry = nil })
	assert.NotPanics(t, func() { Register(kindless("a_b")) })
	got, ok := Lookup("a_b")
	assert.True(t, ok)
	assert.Empty(t, got.Kinds)
	assert.NotPanics(t, func() { Register(valid("c_d")) }, "an underscore in the name of a type with kinds")

	for _, name := range []string{"A_b", "_a", "aB", "a-b"} {
		assert.PanicsWithValue(t, `connector: type "`+name+`": invalid name`, func() { Register(kindless(name)) })
	}
	assert.PanicsWithValue(t, `connector: type "k": unknown kind "bogus"`, func() {
		k := kindless("k")
		k.Kinds = []Kind{"bogus"}
		Register(k)
	})
	assert.PanicsWithValue(t, `connector: type "r": recorded kind "stream" not in Kinds`, func() {
		r := kindless("r")
		r.Recorded = []Kind{KindStream}
		Register(r)
	})
	const session = `: a type without kinds has no Endpoint, QueryContext or AgentPrimary`
	assert.PanicsWithValue(t, `connector: type "e"`+session, func() {
		e := kindless("e")
		e.Endpoint = func(proto.Message) Endpoint { return Endpoint{} }
		Register(e)
	})
	query := func(name string) Type { // the query action the two fields require
		q := kindless(name)
		q.Actions = append(q.Actions, name+".query")
		return q
	}
	assert.NotPanics(t, func() { Register(query("q")) })
	assert.PanicsWithValue(t, `connector: type "c"`+session, func() {
		c := query("c")
		c.QueryContext = map[string]string{"method": "String"}
		Register(c)
	})
	assert.PanicsWithValue(t, `connector: type "p"`+session, func() {
		p := query("p")
		p.AgentPrimary = true
		Register(p)
	})
}
