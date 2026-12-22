package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The kubeconfig belongs to the user, unlike an uploaded one: it is edited as a
// tree of nodes, so that what werbot does not own stays, and refused when an
// edit cannot keep it. Errors carry no text of the file: it holds credentials.

var (
	errKubeconfig = errors.New("not a kubeconfig werbot can edit (one YAML mapping); left unchanged")
	errShared     = errors.New("an entry to change is shared through a YAML anchor or alias; left unchanged")
	errLost       = errors.New("the edited file would not keep its content; left unchanged")
)

type kubeVar struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

type kubeExec struct {
	APIVersion      string    `yaml:"apiVersion"`
	Command         string    `yaml:"command"`
	Args            []string  `yaml:"args"`
	Env             []kubeVar `yaml:"env"`
	InteractiveMode string    `yaml:"interactiveMode"`
}

type kubeUser struct {
	Exec kubeExec `yaml:"exec"`
}

// kubeEntry is what werbot owns of a kubeconfig: the cluster, user and context
// of one name.
type kubeEntry struct {
	name, server string
	user         kubeUser
}

// edit returns the kubeconfig raw with the three entries of e set and its
// context current.
func (e kubeEntry) edit(raw []byte) ([]byte, error) {
	doc, err := parseKubeconfig(raw)
	if err != nil {
		return nil, err
	}
	root := doc.Content[0]
	for _, set := range []func(*yaml.Node) error{e.setCurrent, e.setCluster, e.setUser, e.setContext} {
		if err := set(root); err != nil {
			return nil, err
		}
	}
	return encodeKubeconfig(doc)
}

func (e kubeEntry) setCurrent(root *yaml.Node) error {
	return setValue(root, "current-context", stringNode(e.name))
}

// setCluster keeps what the user added to the cluster while its address stays.
// A CA, a proxy or insecure-skip-tls-verify was meant for that address, so
// another one starts the cluster anew.
func (e kubeEntry) setCluster(root *yaml.Node) error {
	cluster, err := e.owned(root, "clusters", "cluster")
	if err != nil {
		return err
	}
	old, err := lookup(cluster, "server")
	if err != nil {
		return err
	}
	if old == nil || deref(old).Value != e.server {
		if anchored(cluster) {
			return errShared
		}
		cluster.Content = nil
	}
	return setValue(cluster, "server", stringNode(e.server))
}

// setUser replaces the whole user: a token or certificate left beside exec
// would win over it.
func (e kubeEntry) setUser(root *yaml.Node) error {
	entry, err := e.entry(root, "users")
	if err != nil {
		return err
	}
	var user yaml.Node
	if err := user.Encode(e.user); err != nil {
		return err
	}
	return setValue(entry, "user", &user)
}

// setContext keeps the namespace and whatever else the user set on the context.
func (e kubeEntry) setContext(root *yaml.Node) error {
	context, err := e.owned(root, "contexts", "context")
	if err != nil {
		return err
	}
	if err := setValue(context, "cluster", stringNode(e.name)); err != nil {
		return err
	}
	return setValue(context, "user", stringNode(e.name))
}

// owned is the mapping at key of e's entry in list.
func (e kubeEntry) owned(root *yaml.Node, list, key string) (*yaml.Node, error) {
	entry, err := e.entry(root, list)
	if err != nil {
		return nil, err
	}
	return child(entry, key, yaml.MappingNode)
}

// entry is the item of list named e.name, appended when there is none.
func (e kubeEntry) entry(root *yaml.Node, list string) (*yaml.Node, error) {
	seq, err := child(root, list, yaml.SequenceNode)
	if err != nil {
		return nil, err
	}
	found, err := named(seq.Content, e.name)
	switch {
	case err != nil:
		return nil, err
	case len(found) == 0:
		item := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{stringNode("name"), stringNode(e.name)}}
		seq.Content = append(seq.Content, item)
		return item, nil
	case len(found) > 1:
		return nil, fmt.Errorf("%s has two entries named %s; left unchanged", list, e.name)
	case found[0].Kind != yaml.MappingNode || found[0].Anchor != "":
		return nil, errShared
	}
	return found[0], nil
}

// named returns the items that are, or point to, a mapping with that name.
func named(items []*yaml.Node, name string) ([]*yaml.Node, error) {
	var found []*yaml.Node
	for _, item := range items {
		n, err := lookup(deref(item), "name")
		if err != nil {
			return nil, err
		}
		if n != nil && deref(n).Value == name {
			found = append(found, item)
		}
	}
	return found, nil
}

func deref(n *yaml.Node) *yaml.Node {
	if n.Kind == yaml.AliasNode {
		return n.Alias
	}
	return n
}

// lookup is the value of key in the mapping m, nil when m has none or is no
// mapping. A key written twice is refused: readers differ on which one counts.
func lookup(m *yaml.Node, key string) (*yaml.Node, error) {
	var value *yaml.Node
	for i := 0; m.Kind == yaml.MappingNode && i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != key {
			continue
		}
		if value != nil {
			return nil, errKubeconfig
		}
		value = m.Content[i+1]
	}
	return value, nil
}

// child is the collection of kind at key of m, made when m has none or null. It
// is about to change, so it may not be shared.
func child(m *yaml.Node, key string, kind yaml.Kind) (*yaml.Node, error) {
	n, err := lookup(m, key)
	switch {
	case err != nil:
		return nil, err
	case n == nil:
		n = &yaml.Node{Kind: kind}
		m.Content = append(m.Content, stringNode(key), n)
	case n.Anchor != "" || n.Kind == yaml.AliasNode:
		return nil, errShared
	case n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null":
		*n = yaml.Node{Kind: kind, HeadComment: n.HeadComment, LineComment: n.LineComment, FootComment: n.FootComment}
	case n.Kind != kind:
		return nil, errKubeconfig
	}
	if len(n.Content) == 0 {
		unfold(m, n)
	}
	return n, nil
}

// unfold prepares the empty collection n of m for what is added: an empty [] or
// {} would keep it on one line, and a comment behind it would be written after
// some later line, so it moves behind the name.
func unfold(m, n *yaml.Node) {
	n.Style = 0
	if i := slices.Index(m.Content, n); n.LineComment != "" && m.Content[i-1].LineComment == "" {
		m.Content[i-1].LineComment, n.LineComment = n.LineComment, ""
	}
}

// setValue puts value at key of m, keeping the place and the comments of the
// old one. A value others refer to is not replaced.
func setValue(m *yaml.Node, key string, value *yaml.Node) error {
	old, err := lookup(m, key)
	switch {
	case err != nil:
		return err
	case old == nil:
		m.Content = append(m.Content, stringNode(key), value)
	case anchored(old):
		return errShared
	default:
		value.HeadComment, value.LineComment, value.FootComment = old.HeadComment, old.LineComment, old.FootComment
		*old = *value
	}
	return nil
}

func anchored(n *yaml.Node) bool { return n.Anchor != "" || slices.ContainsFunc(n.Content, anchored) }

func stringNode(s string) *yaml.Node {
	n := &yaml.Node{}
	n.SetString(s)
	return n
}

// parseKubeconfig is the one document of raw, a mapping; a blank file is a new
// kubeconfig.
func parseKubeconfig(raw []byte) (*yaml.Node, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("apiVersion: v1\nkind: Config\n")
	}
	var doc, next yaml.Node
	d := yaml.NewDecoder(bytes.NewReader(raw))
	// never err: parsers quote their input
	if d.Decode(&doc) != nil || !errors.Is(d.Decode(&next), io.EOF) || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errKubeconfig
	}
	return &doc, nil
}

// encodeKubeconfig writes doc in the layout of kubectl and reads it back: the
// library can move or drop what it wrote, and then nothing is replaced.
func encodeKubeconfig(doc *yaml.Node) ([]byte, error) {
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	enc.CompactSeqIndent()
	if err := errors.Join(enc.Encode(doc), enc.Close()); err != nil {
		return nil, errLost
	}
	var written yaml.Node
	if yaml.Unmarshal(out.Bytes(), &written) != nil || !sameNodes(doc, &written) || !slices.Equal(comments(doc), comments(&written)) {
		return nil, errLost
	}
	return out.Bytes(), nil
}

// sameNodes compares two trees but for style, position and comments.
func sameNodes(a, b *yaml.Node) bool {
	return a.Kind == b.Kind && a.ShortTag() == b.ShortTag() && a.Value == b.Value && a.Anchor == b.Anchor &&
		slices.EqualFunc(a.Content, b.Content, sameNodes)
}

// comments are the comment lines of a tree in order of their text: reading a
// file back may give a comment to a neighbouring node.
func comments(n *yaml.Node) []string {
	out := strings.FieldsFunc(n.HeadComment+"\n"+n.LineComment+"\n"+n.FootComment, func(r rune) bool { return r == '\n' || r == '\r' })
	for _, c := range n.Content {
		out = append(out, comments(c)...)
	}
	slices.Sort(out)
	return out
}
