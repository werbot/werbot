package ocsf

import (
	"cmp"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit/export"
)

// The OCSF 1.9.0 schema files under testdata/schema validate the output
// without a JSON Schema library: required and at_least_one/just_one of the
// class, its parents and every nested object, enums, attribute names and
// scalar types, class/category/type uids and metadata.version.

// schemaDef is one class, object or profile file.
type schemaDef struct {
	Name        string                     `json:"name"`
	Extends     string                     `json:"extends"`
	Category    string                     `json:"category"`
	UID         int                        `json:"uid"`
	Attributes  map[string]json.RawMessage `json:"attributes"`
	Constraints struct {
		AtLeastOne []string `json:"at_least_one"`
		JustOne    []string `json:"just_one"`
	} `json:"constraints"`
}

type attrDef struct {
	Type        string                     `json:"type"`
	IsArray     bool                       `json:"is_array"`
	Requirement string                     `json:"requirement"`
	Enum        map[string]json.RawMessage `json:"enum"`
}

// resolved is a class or object with its parents and active profiles merged.
type resolved struct {
	attrs               map[string]attrDef
	atLeastOne, justOne []string
}

type schema struct {
	fsys       fs.FS
	dict       map[string]attrDef
	events     map[string]string // event name → file
	classes    map[int]string    // class_uid → file
	categories map[string]int
}

func loadSchema(t *testing.T) *schema {
	t.Helper()
	s := &schema{fsys: os.DirFS("testdata/schema"), events: map[string]string{}, classes: map[int]string{}}
	var dict struct {
		Attributes map[string]attrDef `json:"attributes"`
	}
	var cats struct {
		Attributes map[string]struct {
			UID int `json:"uid"`
		} `json:"attributes"`
	}
	require.NoError(t, s.read("dictionary.json", &dict))
	require.NoError(t, s.read("categories.json", &cats))
	s.dict, s.categories = dict.Attributes, map[string]int{}
	for name, c := range cats.Attributes {
		s.categories[name] = c.UID
	}
	defs := map[string]schemaDef{}
	require.NoError(t, fs.WalkDir(s.fsys, "events", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		var def schemaDef
		if err := s.read(p, &def); err != nil {
			return err
		}
		s.events[def.Name], defs[p] = p, def
		return nil
	}))
	for p, def := range defs {
		if def.UID > 0 {
			s.classes[s.categories[categoryOf(def, defs, s.events)]*1000+def.UID] = p
		}
	}
	return s
}

// categoryOf is the category of def or of its nearest parent with one.
func categoryOf(def schemaDef, defs map[string]schemaDef, events map[string]string) string {
	for def.Category == "" && def.Extends != "" {
		def = defs[events[def.Extends]]
	}
	return def.Category
}

func (s *schema) read(p string, v any) error {
	b, err := fs.ReadFile(s.fsys, p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// resolve merges file p with its parents (dir holds parents: "events" by
// name, "objects" by file) and the profiles in active.
func (s *schema) resolve(p string, active []string) (resolved, error) {
	var chain []schemaDef
	for p != "" {
		var def schemaDef
		if err := s.read(p, &def); err != nil {
			return resolved{}, err
		}
		chain = append(chain, def)
		switch {
		case def.Extends == "":
			p = ""
		case strings.HasPrefix(p, "events/"):
			p = s.events[def.Extends]
		default:
			p = "objects/" + def.Extends + ".json"
		}
	}
	r := resolved{attrs: map[string]attrDef{}}
	for _, def := range slices.Backward(chain) {
		if err := s.merge(&r, def.Attributes, active); err != nil {
			return resolved{}, err
		}
		if c := def.Constraints; len(c.AtLeastOne) > 0 || len(c.JustOne) > 0 { // a child's constraints replace its parent's
			r.atLeastOne, r.justOne = c.AtLeastOne, c.JustOne
		}
	}
	return r, nil
}

// merge adds attrs over r: the dictionary gives types and enums, a later
// definition overrides the requirement and extends the enum.
func (s *schema) merge(r *resolved, attrs map[string]json.RawMessage, active []string) error {
	for name, raw := range attrs {
		if name == "$include" {
			if err := s.include(r, raw, active); err != nil {
				return err
			}
			continue
		}
		var def attrDef
		if err := json.Unmarshal(raw, &def); err != nil {
			return err
		}
		cur, ok := r.attrs[name]
		if !ok {
			cur = s.dict[name]
			cur.Enum = maps.Clone(cur.Enum)
			if cur.Enum == nil {
				cur.Enum = map[string]json.RawMessage{}
			}
		}
		cur.Type = cmp.Or(def.Type, cur.Type)
		cur.Requirement = cmp.Or(def.Requirement, cur.Requirement)
		maps.Copy(cur.Enum, def.Enum)
		r.attrs[name] = cur
	}
	return nil
}

// include merges the included profiles that are active.
func (s *schema) include(r *resolved, raw json.RawMessage, active []string) error {
	var files []string
	if err := json.Unmarshal(raw, &files); err != nil {
		return err
	}
	for _, f := range files {
		if !slices.Contains(active, strings.TrimSuffix(path.Base(f), ".json")) {
			continue
		}
		var def schemaDef
		if err := s.read(f, &def); err != nil {
			return err
		}
		if err := s.merge(r, def.Attributes, active); err != nil {
			return err
		}
	}
	return nil
}

// className is the schema name of class uid.
func (s *schema) className(t *testing.T, uid int) string {
	var def schemaDef
	require.NoError(t, s.read(s.classes[uid], &def))
	return def.Name
}

func TestOCSFRequiredBySchema(t *testing.T) {
	s := loadSchema(t)
	require.Len(t, s.classes, 13, "every class of the table is in testdata/schema")
	for _, chain := range []*export.Chain{nil, {UID: "sink"}} {
		for _, c := range classCases() {
			r, err := Map(eventOf(t, c.n), chain, "1.0.0")
			require.NoError(t, err)
			var m map[string]any
			require.NoError(t, json.Unmarshal(r.Body, &m))
			require.NoError(t, s.validate(m), c.name)
			require.Equal(t, s.className(t, c.uid), r.Name, c.name)
		}
	}
}
