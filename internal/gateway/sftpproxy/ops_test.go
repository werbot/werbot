package sftpproxy

import (
	"reflect"
	"strings"
	"testing"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

const (
	accRead  = shellclass.AccessRead
	accWrite = shellclass.AccessWrite
)

var (
	clsRead        = []shellclass.Class{shellclass.Read}
	clsWrite       = []shellclass.Class{shellclass.Write}
	clsReadWrite   = []shellclass.Class{shellclass.Read, shellclass.Write}
	clsDestructive = []shellclass.Class{shellclass.Destructive}
	clsOpaque      = []shellclass.Class{shellclass.Opaque}
)

// described is what describe returns for one request.
type described struct {
	name    string
	classes []shellclass.Class
	specs   []pathSpec
	checked bool
}

func describeOf(r request) described {
	name, classes, specs, checked := describe(r)
	return described{name, classes, specs, checked}
}

// describeTable holds the expected result for every request of
// requestCases (one per request type and known extension).
var describeTable = map[string]described{
	"open":          {"open", clsWrite, []pathSpec{{raw: "/a/f", access: accWrite, follow: true}}, true},
	"open no attrs": {"open", clsRead, []pathSpec{{raw: "f", access: accRead, follow: true}}, true},
	"close":         {},
	"read":          {},
	"write":         {},
	"fstat":         {},
	"readdir":       {},
	"lstat":         {"lstat", clsRead, []pathSpec{{raw: "l", access: accRead}}, true},
	"setstat":       {"setstat", clsWrite, []pathSpec{{raw: "s", access: accWrite, follow: true}}, true},
	"fsetstat":      {"fsetstat", clsWrite, []pathSpec{{handle: "h1", access: accWrite}}, true},
	"opendir":       {"opendir", clsRead, []pathSpec{{raw: "/d", access: accRead, follow: true}}, true},
	"remove":        {"remove", clsDestructive, []pathSpec{{raw: "victim", access: accWrite}}, true},
	"mkdir":         {"mkdir", clsWrite, []pathSpec{{raw: "new", access: accWrite}}, true},
	"rmdir":         {"rmdir", clsDestructive, []pathSpec{{raw: "old", access: accWrite}}, true},
	"realpath":      {"realpath", clsRead, nil, true},
	"stat":          {"stat", clsRead, []pathSpec{{raw: "s", access: accRead, follow: true}}, true},
	"rename":        {"rename", clsWrite, []pathSpec{{raw: "a", access: accWrite}, {raw: "b", access: accWrite}}, true},
	"readlink":      {"readlink", clsRead, []pathSpec{{raw: "l", access: accRead}}, true},
	// Wire order is target "t", then link "l"; the specs follow the text.
	"symlink":      {"symlink", clsWrite, []pathSpec{{raw: "l", access: accWrite}, {raw: "t", access: accRead, follow: true, linkTarget: true}}, true},
	"posix-rename": {"posix-rename@openssh.com", clsWrite, []pathSpec{{raw: "a", access: accWrite}, {raw: "b", access: accWrite}}, true},
	// Ruling T4-a: the old path is resolved through a final link.
	"hardlink":           {"hardlink@openssh.com", clsWrite, []pathSpec{{raw: "a", access: accWrite, follow: true}, {raw: "b", access: accWrite}}, true},
	"statvfs":            {"statvfs@openssh.com", clsRead, []pathSpec{{raw: "/", access: accRead, follow: true}}, true},
	"expand-path":        {"expand-path@openssh.com", clsRead, nil, true},
	"lsetstat":           {"lsetstat@openssh.com", clsWrite, []pathSpec{{raw: "l", access: accWrite}}, true},
	"fstatvfs":           {"fstatvfs@openssh.com", clsRead, []pathSpec{{handle: "h1", access: accRead}}, true},
	"fsync":              {"fsync@openssh.com", clsWrite, []pathSpec{{handle: "h1", access: accWrite}}, true},
	"copy-data":          {"copy-data", clsReadWrite, []pathSpec{{handle: "h1", access: accRead}, {handle: "h2", access: accWrite}}, true},
	"limits":             {"limits@openssh.com", clsRead, nil, true},
	"home-directory":     {"home-directory", clsRead, nil, true},
	"users-groups-by-id": {"users-groups-by-id@openssh.com", clsRead, nil, true},
	"unknown extension":  {"foo@example.com", clsOpaque, nil, true},
}

// Every request the parser accepts maps to its table row; the wire packets
// come from requestCases, so a parser layout and a table row cannot drift.
func TestDescribeTable(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range requestCases {
		want, ok := describeTable[c.name]
		if !ok {
			t.Errorf("%s: no describe row", c.name)
			continue
		}
		seen[c.name] = true
		r, err := parseRequest(c.p)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := describeOf(r); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v; want %+v", c.name, got, want)
		}
	}
	for name := range describeTable {
		if !seen[name] {
			t.Errorf("row %q has no request case", name)
		}
	}
}

// A checked op always carries at least one class (the policy decides on
// classes), and only READ, WRITE, READDIR, FSTAT and CLOSE skip the check.
func TestDescribeCheckedHasClasses(t *testing.T) {
	unchecked := map[byte]bool{typeRead: true, typeWrite: true, typeReaddir: true, typeFstat: true, typeClose: true}
	for _, c := range requestCases {
		r, err := parseRequest(c.p)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		d := describeOf(r)
		if d.checked == unchecked[r.typ] {
			t.Errorf("%s: checked %v", c.name, d.checked)
		}
		if d.checked && len(d.classes) == 0 {
			t.Errorf("%s: checked without classes", c.name)
		}
	}
}

// Handle ops are checked by the access the op needs, not the mode the handle
// was opened with: FSETSTAT and fsync on a read handle are writes.
func TestDescribeHandleOpsWrite(t *testing.T) {
	for _, r := range []request{
		{typ: typeFsetstat, handles: []string{"rh"}},
		{typ: typeExtended, ext: "fsync@openssh.com", handles: []string{"rh"}},
	} {
		d := describeOf(r)
		want := []pathSpec{{handle: "rh", access: accWrite}}
		if !reflect.DeepEqual(d.classes, clsWrite) || !reflect.DeepEqual(d.specs, want) {
			t.Errorf("%d %s: %+v", r.typ, r.ext, d)
		}
	}
}

func TestOpenClasses(t *testing.T) {
	rd := pathSpec{raw: "p", access: accRead, follow: true}
	wr := pathSpec{raw: "p", access: accWrite, follow: true}
	cases := []struct {
		name    string
		pflags  uint32
		classes []shellclass.Class
		specs   []pathSpec
	}{
		{"read", pflagRead, clsRead, []pathSpec{rd}},
		{"write creat trunc", pflagWrite | pflagCreat | pflagTrunc, clsWrite, []pathSpec{wr}},
		{"read write", pflagRead | pflagWrite, clsReadWrite, []pathSpec{rd, wr}},
		{"append", pflagAppend, clsWrite, []pathSpec{wr}},
		{"creat", pflagCreat, clsWrite, []pathSpec{wr}},
		{"trunc", pflagTrunc, clsWrite, []pathSpec{wr}},
		{"creat excl", pflagCreat | pflagExcl, clsWrite, []pathSpec{wr}},
		{"read excl", pflagRead | pflagExcl, clsRead, []pathSpec{rd}},
		// The target opens a file without access flags read-only.
		{"no flags", 0, clsRead, []pathSpec{rd}},
		{"excl only", pflagExcl, clsRead, []pathSpec{rd}},
		// Flags v3 does not define are writes (fail closed).
		{"unknown flag", 0x40, clsWrite, []pathSpec{wr}},
		{"read unknown flag", pflagRead | 0x80000000, clsReadWrite, []pathSpec{rd, wr}},
	}
	for _, c := range cases {
		d := describeOf(request{typ: typeOpen, paths: []string{"p"}, pflags: c.pflags})
		if d.name != "open" || !d.checked || !reflect.DeepEqual(d.classes, c.classes) || !reflect.DeepEqual(d.specs, c.specs) {
			t.Errorf("%s: %+v", c.name, d)
		}
	}
}

func TestUnknownExtensionOpaque(t *testing.T) {
	n64 := strings.Repeat("x", 64)
	cases := []struct{ ext, name string }{
		{"foo@example.com", "foo@example.com"},
		{n64, n64},
		{n64 + "x", "extended"},
		{"", "extended"},
		// Names are printable US-ASCII without spaces (RFC 4251 §6), so the
		// op text and its first word stay unambiguous.
		{"foo /etc/passwd", "extended"},
		{"a\x00b", "extended"},
		{"a\x01", "extended"},
		{"a\x7f", "extended"},
		{"é@example.com", "extended"},
		{"\xff", "extended"},
		// A request type's name is never an extension's sftp_op.
		{"remove", "extended"},
		{"open", "extended"},
		{"read", "extended"},
	}
	for _, c := range cases {
		d := describeOf(request{typ: typeExtended, ext: c.ext})
		want := described{c.name, clsOpaque, nil, true}
		if !reflect.DeepEqual(d, want) {
			t.Errorf("%q: %+v; want %+v", c.ext, d, want)
		}
	}
}

// A request type without a row is checked as opaque, never passed.
func TestDescribeUnknownTypeOpaque(t *testing.T) {
	d := describeOf(request{typ: typeInit})
	if want := (described{"extended", clsOpaque, nil, true}); !reflect.DeepEqual(d, want) {
		t.Errorf("%+v; want %+v", d, want)
	}
}

func TestOpText(t *testing.T) {
	ref := func(p string, a shellclass.Access) shellclass.PathRef { return shellclass.PathRef{Path: p, Access: a} }
	cases := []struct {
		op   Op
		want string
	}{
		{Op{Name: "rename", Paths: []shellclass.PathRef{ref("/a", accWrite), ref("/b", accWrite)}}, "rename /a -> /b"},
		{Op{Name: "limits@openssh.com"}, "limits@openssh.com"},
		{Op{Name: "symlink", Paths: []shellclass.PathRef{ref("/u/l", accWrite), ref("/etc", accRead)}}, "symlink /u/l -> /etc"},
		{Op{Name: "copy-data", Paths: []shellclass.PathRef{ref("/s", accRead), ref("/d", accWrite)}}, "copy-data /s -> /d"},
		{Op{Name: "stat", Paths: []shellclass.PathRef{ref("/x", accRead)}}, "stat /x"},
		// OPEN for read and write names its one path once.
		{Op{Name: "open", Paths: []shellclass.PathRef{ref("/a", accRead), ref("/a", accWrite)}}, "open /a"},
		// Ruling T4-d: a path holding " -> " is quoted, so one path never reads as two.
		{Op{Name: "remove", Paths: []shellclass.PathRef{ref("/a -> /b", accWrite)}}, `remove "/a -> /b"`},
		{Op{Name: "rename", Paths: []shellclass.PathRef{ref("/x", accWrite), ref("/a -> /b", accWrite)}}, `rename /x -> "/a -> /b"`},
		{Op{Name: "stat", Paths: []shellclass.PathRef{ref("/a b->c", accRead)}}, "stat /a b->c"},
		// So is a path holding " [= " or starting with '"': neither reads as a
		// bracket or a quoted path.
		{Op{Name: "remove", Paths: []shellclass.PathRef{ref("a [= b", accWrite)}}, `remove "a [= b"`},
		{Op{Name: "remove", Paths: []shellclass.PathRef{ref(`"q" -x`, accWrite)}}, `remove "\"q\" -x"`},
		// Ruling T5-a: the client's raw paths of a refused op are quoted once.
		{Op{Name: "stat", Paths: []shellclass.PathRef{ref("rel", accRead)}, raw: true}, `stat "rel"`},
		{Op{Name: "rename", Paths: []shellclass.PathRef{ref("a -> b", accWrite), ref("c", accWrite)}, raw: true}, `rename "a -> b" -> "c"`},
		// Ruling T5-d: the target's reading of an entry named with a final "/"
		// follows it in brackets, never as its own hop; brackets quote as T4-d.
		{Op{Name: "posix-rename@openssh.com", Paths: []shellclass.PathRef{ref("/h/a/link", accWrite), ref("/srv/dir", accWrite), ref("/h/b", accWrite)}, followed: []int{1}},
			"posix-rename@openssh.com /h/a/link/ [= /srv/dir] -> /h/b"},
		{Op{Name: "lstat", Paths: []shellclass.PathRef{ref("/h/l", accRead), ref("/x -> y", accRead)}, followed: []int{1}}, `lstat /h/l/ [= "/x -> y"]`},
		// A destination equal to the bracketed path is still shown.
		{Op{Name: "posix-rename@openssh.com", Paths: []shellclass.PathRef{ref("/h/in/l", accWrite), ref("/o/sub", accWrite), ref("/o/sub", accWrite)}, followed: []int{1}},
			"posix-rename@openssh.com /h/in/l/ [= /o/sub] -> /o/sub"},
	}
	for _, c := range cases {
		if got := c.op.Text(); got != c.want {
			t.Errorf("%q; want %q", got, c.want)
		}
	}
}
