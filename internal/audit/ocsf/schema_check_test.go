package ocsf

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// validate checks the OCSF event m.
func (s *schema) validate(m map[string]any) error {
	md, _ := m["metadata"].(map[string]any)
	if md["version"] != "1.9.0" {
		return fmt.Errorf("metadata.version %v", md["version"])
	}
	var active []string
	for _, p := range md["profiles"].([]any) {
		active = append(active, p.(string))
	}
	classUID, activity := int(m["class_uid"].(float64)), int(m["activity_id"].(float64))
	file, ok := s.classes[classUID]
	if !ok {
		return fmt.Errorf("class_uid %d not in the schema", classUID)
	}
	if got := int(m["category_uid"].(float64)); got != classUID/1000 {
		return fmt.Errorf("category_uid %d of class %d", got, classUID)
	}
	if got := int(m["type_uid"].(float64)); got != classUID*100+activity {
		return fmt.Errorf("type_uid %d, want %d", got, classUID*100+activity)
	}
	r, err := s.resolve(file, active)
	if err != nil {
		return err
	}
	for name, uid := range map[string]int{"class_uid": classUID, "category_uid": classUID / 1000} {
		a := r.attrs[name] // compiled, the enum is the class's own uid
		a.Enum = map[string]json.RawMessage{strconv.Itoa(uid): json.RawMessage(`{}`)}
		r.attrs[name] = a
	}
	return s.check("", m, r, active)
}

// check validates object m against r and recurses into nested objects.
func (s *schema) check(at string, m map[string]any, r resolved, active []string) error {
	if err := present(at, m, r); err != nil {
		return err
	}
	for name, v := range m {
		def, ok := r.attrs[name]
		if !ok {
			return fmt.Errorf("%s%s: not an attribute", at, name)
		}
		if err := s.value(at+name, v, def, active); err != nil {
			return err
		}
	}
	return nil
}

// value checks one attribute value: array, enum, scalar type or object.
func (s *schema) value(at string, v any, def attrDef, active []string) error {
	if def.IsArray {
		vs, ok := v.([]any)
		if !ok {
			return fmt.Errorf("%s: not an array", at)
		}
		for i, e := range vs {
			if err := s.value(at+"["+strconv.Itoa(i)+"]", e, attrDef{Type: def.Type, Enum: def.Enum}, active); err != nil {
				return err
			}
		}
		return nil
	}
	if len(def.Enum) > 0 {
		if f, ok := v.(float64); !ok || def.Enum[strconv.Itoa(int(f))] == nil {
			return fmt.Errorf("%s: %v not in the enum", at, v)
		}
	}
	return s.typed(at, v, def.Type, active)
}

// typed checks v against a dictionary type: a scalar or an object file.
func (s *schema) typed(at string, v any, typ string, active []string) error {
	var ok bool
	switch typ {
	case "object", "json_t":
		return nil
	case "integer_t", "long_t", "port_t", "timestamp_t", "float_t":
		_, ok = v.(float64)
	case "boolean_t":
		_, ok = v.(bool)
	default:
		if strings.HasSuffix(typ, "_t") {
			_, ok = v.(string)
			break
		}
		m, isObj := v.(map[string]any)
		if !isObj {
			return fmt.Errorf("%s: not an object %s", at, typ)
		}
		r, err := s.resolve("objects/"+typ+".json", active)
		if err != nil {
			return fmt.Errorf("%s: %w", at, err)
		}
		return s.check(at+".", m, r, active)
	}
	if !ok {
		return fmt.Errorf("%s: %v is not %s", at, v, typ)
	}
	return nil
}

// present checks the required attributes and the constraints of r on m.
func present(at string, m map[string]any, r resolved) error {
	for name, def := range r.attrs {
		if _, ok := m[name]; !ok && def.Requirement == "required" {
			return fmt.Errorf("%s%s: required", at, name)
		}
	}
	set := func(k string) bool { _, ok := m[k]; return ok }
	if len(r.atLeastOne) > 0 && !slices.ContainsFunc(r.atLeastOne, set) {
		return fmt.Errorf("%s: none of %v", at, r.atLeastOne)
	}
	if len(r.justOne) > 0 && len(slices.DeleteFunc(slices.Clone(r.justOne), func(k string) bool { return !set(k) })) != 1 {
		return fmt.Errorf("%s: not just one of %v", at, r.justOne)
	}
	return nil
}
