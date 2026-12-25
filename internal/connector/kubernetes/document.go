package kubernetes

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// maxKeys bounds the keys of one mapping: the library compares them pairwise
// when it decodes, so a file of nothing but keys would cost seconds of CPU.
const maxKeys = 256

// document is the one YAML document of b as a tree of nodes, refused when it
// has what a kubeconfig never needs. A tree of nodes expands no alias, so it
// is checked before anything is made of it; the library bounds its depth.
func document(b []byte) (yaml.Node, error) {
	var doc, next yaml.Node
	// The library copies the prefix of a %TAG directive into every tag of its
	// handle while it parses, before plain sees the tree: 64 KiB could allocate
	// hundreds of MiB. It also reads UTF-16, where the text would not be found;
	// a NUL byte tells that, and a kubeconfig has none.
	if bytes.IndexByte(b, 0) >= 0 || bytes.Contains(b, []byte("%TAG")) {
		return doc, errNotValid
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	// An empty file has no document: the zero node, which decodes to nothing.
	if err := d.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return doc, errNotValid // never err: parsers quote their input
	}
	if !errors.Is(d.Decode(&next), io.EOF) || !plain(&doc) {
		return doc, errNotValid
	}
	return doc, nil
}

// plain reports whether the tree of n has no anchor, so no alias either (one
// cannot be without the other), and no mapping that two readers could take
// differently (plainKeys).
func plain(n *yaml.Node) bool {
	if n.Anchor != "" || n.Kind == yaml.MappingNode && !plainKeys(n.Content) {
		return false
	}
	return !slices.ContainsFunc(n.Content, func(c *yaml.Node) bool { return !plain(c) })
}

// plainKeys reports whether the keys of a mapping, every other node of
// content, are at most maxKeys strings (a merge key, a mapping or a list is not
// one) and none is written twice, in any case.
func plainKeys(content []*yaml.Node) bool {
	if len(content) > 2*maxKeys {
		return false
	}
	seen := map[string]bool{}
	for i := 0; i < len(content); i += 2 {
		k := content[i]
		name := strings.ToLower(k.Value)
		if k.ShortTag() != "!!str" || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}
