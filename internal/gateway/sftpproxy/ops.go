package sftpproxy

import (
	"slices"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// OPEN pflags of draft-ietf-secsh-filexfer-02.
const (
	pflagRead   = 0x1
	pflagWrite  = 0x2
	pflagAppend = 0x4
	pflagCreat  = 0x8
	pflagTrunc  = 0x10
	pflagExcl   = 0x20
)

// maxExtensionName bounds an unknown extension's name in sftp_op; a longer
// or unprintable name is "extended".
const maxExtensionName = 64

// Op is one checked SFTP operation as the guard sees it.
type Op struct {
	Name    string               // context.sftp_op
	Paths   []shellclass.PathRef // resolved at the target, absolute, in text order
	Classes []shellclass.Class   // ascending, at least one
	Home    string               // the login's home (REALPATH "." at start), for "~" in rules
	// Recheck marks the OPEN or OPENDIR of an open handle decided again
	// after a snapshot change: the guard asks for no approval.
	Recheck bool
	// followed are the indexes of Paths that are the target's reading,
	// through a final link, of the entry before them, named with a final
	// "/" (Ruling T5-b); Text shows them in brackets (Ruling T5-d).
	followed []int
	// raw marks Paths as the client's raw paths (or handles) of an op the
	// gateway refused itself; Text quotes every one (Ruling T5-a).
	raw bool
}

// Text is the op's log and approval text: "<Name> <path>[ -> <path2>]",
// just Name without paths. A path repeated next to itself (OPEN for read and
// write) appears once; a path holding " -> " or " [= ", or starting with
// '"', is quoted, so it never reads as two paths or a quoted one (Ruling T4-d). A
// followed path stays with its entry: "<entry>/ [= <path>]" (Ruling T5-d);
// a path after it is always shown, equal or not.
func (o Op) Text() string {
	var b strings.Builder
	b.WriteString(o.Name)
	for i, p := range o.Paths {
		followed := slices.Contains(o.followed, i)
		switch {
		case i == 0:
			b.WriteByte(' ')
		case followed:
			b.WriteString(" [= ")
		case p.Path == o.Paths[i-1].Path && !slices.Contains(o.followed, i-1):
			continue
		default:
			b.WriteString(" -> ")
		}
		text := p.Path
		if slices.Contains(o.followed, i+1) {
			text += "/"
		}
		b.WriteString(o.logPath(text))
		if followed {
			b.WriteByte(']')
		}
	}
	return b.String()
}

// logPath is p as Text writes it: quoted when it is a raw path, holds " -> "
// or " [= ", or starts with '"', so it never reads as two paths or a quoted one.
func (o Op) logPath(p string) string {
	if o.raw || strings.Contains(p, " -> ") || strings.Contains(p, " [= ") || strings.HasPrefix(p, `"`) {
		return strconv.Quote(p)
	}
	return p
}

// pathSpec is one path an op touches, before resolution at the target: the
// client's raw path or a handle, the access the op needs, whether the path
// follows a final symlink (otherwise parent + name), and whether it is a
// symlink target (relative to the link's directory).
type pathSpec struct {
	raw, handle string
	access      shellclass.Access
	follow      bool
	linkTarget  bool
}

// opRule is a checked op of fixed shape: its classes and the access of each
// path (or, with handles, each handle) in wire order. A rule with fewer
// accesses than the request has paths leaves the rest unchecked
// (REALPATH, expand-path: names, not file access). follow applies to the
// first path only (a hardlink's new path is parent + name).
type opRule struct {
	classes []shellclass.Class
	access  []shellclass.Access
	follow  bool
	handles bool
}

var (
	classRead        = []shellclass.Class{shellclass.Read}
	classWrite       = []shellclass.Class{shellclass.Write}
	classDestructive = []shellclass.Class{shellclass.Destructive}
	classOpaque      = []shellclass.Class{shellclass.Opaque}
	accessRead       = []shellclass.Access{shellclass.AccessRead}
	accessWrite      = []shellclass.Access{shellclass.AccessWrite}
	accessWrite2     = []shellclass.Access{shellclass.AccessWrite, shellclass.AccessWrite}
)

// opDef is a request type or extension the gateway knows: its sftp_op name
// (types only; an extension is its own name), the field layout of its
// request and, for a checked one, its rule. Field layouts: p path, h handle,
// f pflags, o uint64 offset, l uint32 length, d data, a attributes, O skipped
// uint64, s skipped string. An op without a rule (OPEN, SYMLINK, the
// unchecked ones) is described by describe itself.
type opDef struct {
	name, layout string
	rule         opRule
}

// typeDefs are the request types (types 3–20, Ruling G13).
var typeDefs = map[byte]opDef{
	typeOpen: {name: "open", layout: "pfa"}, typeClose: {name: "close", layout: "h"},
	typeRead: {name: "read", layout: "hol"}, typeWrite: {name: "write", layout: "hod"},
	typeFstat: {name: "fstat", layout: "h"}, typeReaddir: {name: "readdir", layout: "h"},
	typeSymlink:  {name: "symlink", layout: "pp"},
	typeOpendir:  {name: "opendir", layout: "p", rule: opRule{classes: classRead, access: accessRead, follow: true}},
	typeStat:     {name: "stat", layout: "p", rule: opRule{classes: classRead, access: accessRead, follow: true}},
	typeLstat:    {name: "lstat", layout: "p", rule: opRule{classes: classRead, access: accessRead}},
	typeReadlink: {name: "readlink", layout: "p", rule: opRule{classes: classRead, access: accessRead}},
	typeRealpath: {name: "realpath", layout: "p", rule: opRule{classes: classRead}},
	typeSetstat:  {name: "setstat", layout: "pa", rule: opRule{classes: classWrite, access: accessWrite, follow: true}},
	typeMkdir:    {name: "mkdir", layout: "pa", rule: opRule{classes: classWrite, access: accessWrite}},
	typeRemove:   {name: "remove", layout: "p", rule: opRule{classes: classDestructive, access: accessWrite}},
	typeRmdir:    {name: "rmdir", layout: "p", rule: opRule{classes: classDestructive, access: accessWrite}},
	typeRename:   {name: "rename", layout: "pp", rule: opRule{classes: classWrite, access: accessWrite2}},
	typeFsetstat: {name: "fsetstat", layout: "ha", rule: opRule{classes: classWrite, access: accessWrite, handles: true}},
}

// extDefs are the OpenSSH extensions the gateway knows (OpenSSH PROTOCOL);
// any other extension is read by name only and is opaque.
var extDefs = map[string]opDef{
	"posix-rename@openssh.com":       {layout: "pp", rule: opRule{classes: classWrite, access: accessWrite2}},
	"hardlink@openssh.com":           {layout: "pp", rule: opRule{classes: classWrite, access: accessWrite2, follow: true}}, // Ruling T4-a
	"statvfs@openssh.com":            {layout: "p", rule: opRule{classes: classRead, access: accessRead, follow: true}},
	"lsetstat@openssh.com":           {layout: "pa", rule: opRule{classes: classWrite, access: accessWrite}},
	"fsync@openssh.com":              {layout: "h", rule: opRule{classes: classWrite, access: accessWrite, handles: true}},
	"fstatvfs@openssh.com":           {layout: "h", rule: opRule{classes: classRead, access: accessRead, handles: true}},
	"expand-path@openssh.com":        {layout: "p", rule: opRule{classes: classRead}},
	"limits@openssh.com":             {rule: opRule{classes: classRead}},
	"home-directory":                 {layout: "s", rule: opRule{classes: classRead}},
	"users-groups-by-id@openssh.com": {layout: "ss", rule: opRule{classes: classRead}},
	"copy-data": {layout: "hOOhO", rule: opRule{
		classes: []shellclass.Class{shellclass.Read, shellclass.Write},
		access:  []shellclass.Access{shellclass.AccessRead, shellclass.AccessWrite},
		handles: true,
	}},
}

// describe maps a parsed request to its sftp_op name, classes and the paths
// to resolve and check. checked false (READ, WRITE, READDIR, FSTAT, CLOSE)
// means the request goes to the target without a decision. An unknown
// extension, or a type without a rule, is opaque with no paths.
func describe(r request) (string, []shellclass.Class, []pathSpec, bool) {
	switch r.typ {
	case typeRead, typeWrite, typeReaddir, typeFstat, typeClose:
		return "", nil, nil, false
	case typeOpen:
		classes, specs := openSpecs(r.paths[0], r.pflags)
		return typeDefs[r.typ].name, classes, specs, true
	case typeSymlink: // OpenSSH sends the target first, then the link
		return typeDefs[r.typ].name, classWrite, []pathSpec{
			{raw: r.paths[1], access: shellclass.AccessWrite},
			{raw: r.paths[0], access: shellclass.AccessRead, follow: true, linkTarget: true},
		}, true
	}
	def := typeDefs[r.typ]
	if r.typ == typeExtended {
		def = extDefs[r.ext]
		def.name = r.ext
	}
	if def.rule.classes == nil {
		return extensionName(def.name), classOpaque, nil, true
	}
	return def.name, def.rule.classes, def.rule.specs(r), true
}

// specs lists the request's paths (or handles) with the rule's access.
func (o opRule) specs(r request) []pathSpec {
	var specs []pathSpec
	for i, a := range o.access {
		if o.handles {
			specs = append(specs, pathSpec{handle: r.handles[i], access: a})
		} else {
			specs = append(specs, pathSpec{raw: r.paths[i], access: a, follow: o.follow && i == 0})
		}
	}
	return specs
}

// openSpecs classifies an OPEN by its pflags: any flag but READ and EXCL
// (WRITE, APPEND, CREAT, TRUNC, or one v3 does not define) is a write; READ,
// or no write flag (the target then opens read-only), is a read.
func openSpecs(path string, pflags uint32) ([]shellclass.Class, []pathSpec) {
	write := pflags&^(pflagRead|pflagExcl) != 0
	var classes []shellclass.Class
	var specs []pathSpec
	if pflags&pflagRead != 0 || !write {
		classes = append(classes, shellclass.Read)
		specs = append(specs, pathSpec{raw: path, access: shellclass.AccessRead, follow: true})
	}
	if write {
		classes = append(classes, shellclass.Write)
		specs = append(specs, pathSpec{raw: path, access: shellclass.AccessWrite, follow: true})
	}
	return classes, specs
}

// extensionName is the sftp_op of an unknown extension: its name when it is
// 1–64 bytes of printable US-ASCII without spaces (RFC 4251 §6) and no
// request type's name, else "extended".
func extensionName(n string) string {
	bad := func(c rune) bool { return c <= ' ' || c > '~' }
	if n == "" || len(n) > maxExtensionName || strings.ContainsFunc(n, bad) {
		return "extended"
	}
	for _, d := range typeDefs {
		if d.name == n {
			return "extended"
		}
	}
	return n
}
