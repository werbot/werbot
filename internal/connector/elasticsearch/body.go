package elasticsearch

import (
	"encoding/json/v2"
	"strings"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// body reads the body of a request: a script anywhere is opaque, index
// references anywhere are tables; _bulk, _msearch, _mget, _mtermvectors,
// _reindex and _aliases name their indices there (def for an entry without
// one). It reports false for a body it cannot read. JSON is decoded with
// encoding/json/v2, which refuses duplicate names at any depth and invalid
// UTF-8 (Ruling T5-a).
func (a *acc) body(t target, def []string, body []byte) bool {
	if len(body) == 0 {
		return true
	}
	api := t.seg(0)
	switch api {
	case "_bulk":
		return a.bulk(body, def)
	case "_msearch":
		return a.msearch(body, def)
	}
	v, ok := a.json(body)
	if !ok {
		return false
	}
	switch api {
	case "_mget", "_mtermvectors":
		return a.docs(v, def)
	case "_reindex":
		return a.reindex(v, def)
	case "_aliases":
		return a.aliases(v, def)
	}
	return true
}

// json decodes one JSON value and scans it.
func (a *acc) json(b []byte) (any, bool) {
	var v any
	if json.Unmarshal(b, &v) != nil || !a.scan(v) {
		return nil, false
	}
	return v, true
}

// refKeys are the keys whose value names indices: terms lookups, like
// documents, lookup runtime fields, percolate and indexed shapes, … .
var refKeys = set("index", "_index", "indices", "target_index")

// scan marks a key "script" or "<name>_script" at any depth opaque and
// reads the index names under refKeys at any depth. It reports false for
// a reference it cannot read.
func (a *acc) scan(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		return a.scanObject(v)
	case []any:
		for _, x := range v {
			if !a.scan(x) {
				return false
			}
		}
	}
	return true
}

// scanObject is scan of one JSON object.
func (a *acc) scanObject(m map[string]any) bool {
	for k, x := range m {
		if k == "script" || strings.HasSuffix(k, "_script") {
			a.add(shellclass.Opaque)
		}
		if refKeys[k] && !a.ref(x) || !a.scan(x) {
			return false
		}
	}
	return true
}

// ref reads the value of a refKeys key: a name or an array of names. An
// object (index settings) or a boolean (the mapping option "index") names
// no index; any other value fails.
func (a *acc) ref(v any) bool {
	switch v.(type) {
	case map[string]any, bool:
		return true
	case string, []any:
		idx, ok := indexOf(v, nil)
		a.refs = append(a.refs, idx...)
		return ok
	}
	return false
}

// docs reads the indices of _mget and _mtermvectors: docs[]._index, def
// for ids and for a doc without one. docs and ids must be arrays, each doc
// an object.
func (a *acc) docs(v any, def []string) bool {
	m, _ := v.(map[string]any)
	if ids, ok := m["ids"]; ok {
		if _, ok := ids.([]any); !ok {
			return false
		}
		a.touch(def)
	}
	docs, ok := array(m, "docs")
	for _, d := range docs {
		doc, isDoc := d.(map[string]any)
		idx, isIndex := indexOf(doc["_index"], def)
		if !isDoc || !isIndex {
			return false
		}
		a.touch(idx)
	}
	return ok
}

// array is m[key] as an array: nil and ok when absent, not ok when it is
// something else.
func array(m map[string]any, key string) ([]any, bool) {
	x, present := m[key]
	s, ok := x.([]any)
	return s, ok || !present
}

// reindex reads source.index (read) and dest.index (written); a
// source.remote is egress.
func (a *acc) reindex(v any, def []string) bool {
	src := field(v, "source")
	if field(src, "remote") != nil {
		a.add(shellclass.Egress)
	}
	from, ok := indexOf(field(src, "index"), def)
	to, ok2 := indexOf(field(field(v, "dest"), "index"), def)
	if !ok || !ok2 {
		return false
	}
	a.read(from)
	a.write(to)
	return true
}

// aliases reads the index and alias names of _aliases actions; a
// remove_index action deletes an index. actions must be an array of
// objects of objects.
func (a *acc) aliases(v any, def []string) bool {
	m, _ := v.(map[string]any)
	actions, ok := array(m, "actions")
	for _, action := range actions {
		act, isObject := action.(map[string]any)
		if !isObject {
			return false
		}
		for name, spec := range act {
			if name == "remove_index" {
				a.add(shellclass.Destructive)
			}
			if !a.aliasSpec(spec, def) {
				return false
			}
		}
	}
	return ok
}

// aliasSpec touches the index and alias names of one _aliases action.
func (a *acc) aliasSpec(spec any, def []string) bool {
	m, ok := spec.(map[string]any)
	for _, key := range []string{"index", "indices", "alias", "aliases"} {
		if x, present := m[key]; present {
			idx, isName := indexOf(x, def)
			if !isName {
				return false
			}
			a.touch(idx)
		}
	}
	return ok
}

// field is v[key] when v is a JSON object, else nil.
func field(v any, key string) any {
	m, _ := v.(map[string]any)
	return m[key]
}

// indexOf is the index names of an index field: a string expression or an
// array of them; def when absent. Any other value fails.
func indexOf(v any, def []string) ([]string, bool) {
	switch v := v.(type) {
	case nil:
		return def, true
	case string:
		return names(v), true
	case []any:
		out := []string{}
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				return nil, false
			}
			out = append(out, names(s)...)
		}
		if len(out) == 0 {
			return star, true
		}
		return out, true
	}
	return nil, false
}
