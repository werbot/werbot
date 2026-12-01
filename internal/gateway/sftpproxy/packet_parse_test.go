package sftpproxy

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"
)

// attrs is a v3 attribute block with every flag set and one extended pair.
var attrs = cat(u32(0x8000000f), u64(10), u32(1), u32(2), u32(0o644), u32(3), u32(4), u32(1), str("a@b"), str("v"))

// ext is an EXTENDED request body: the name, then the fields.
func ext(name string, fields ...[]byte) []byte { return cat(append([][]byte{str(name)}, fields...)...) }

// requestCases are the client requests OpenSSH sends, one per type and
// known extension; FuzzPacket seeds from them.
var requestCases = []struct {
	name string
	p    packet
	want request
}{
	{"open", packet{typeOpen, 1, cat(str("/a/f"), u32(0x1a), attrs)}, request{typ: typeOpen, paths: []string{"/a/f"}, pflags: 0x1a}},
	{"open no attrs", packet{typeOpen, 1, cat(str("f"), u32(1), u32(0))}, request{typ: typeOpen, paths: []string{"f"}, pflags: 1}},
	{"close", packet{typeClose, 2, str("h1")}, request{typ: typeClose, handles: []string{"h1"}}},
	{"read", packet{typeRead, 3, cat(str("h1"), u64(1<<40), u32(32768))}, request{typ: typeRead, handles: []string{"h1"}, offset: 1 << 40, length: 32768}},
	{"write", packet{typeWrite, 4, cat(str("h1"), u64(5), str("hello"))}, request{typ: typeWrite, handles: []string{"h1"}, offset: 5, data: []byte("hello")}},
	{"lstat", packet{typeLstat, 5, str("l")}, request{typ: typeLstat, paths: []string{"l"}}},
	{"fstat", packet{typeFstat, 6, str("h1")}, request{typ: typeFstat, handles: []string{"h1"}}},
	{"setstat", packet{typeSetstat, 7, cat(str("s"), attrs)}, request{typ: typeSetstat, paths: []string{"s"}}},
	{"fsetstat", packet{typeFsetstat, 8, cat(str("h1"), u32(4), u32(0o600))}, request{typ: typeFsetstat, handles: []string{"h1"}}},
	{"opendir", packet{typeOpendir, 9, str("/d")}, request{typ: typeOpendir, paths: []string{"/d"}}},
	{"readdir", packet{typeReaddir, 10, str("h2")}, request{typ: typeReaddir, handles: []string{"h2"}}},
	{"remove", packet{typeRemove, 11, str("victim")}, request{typ: typeRemove, paths: []string{"victim"}}},
	{"mkdir", packet{typeMkdir, 12, cat(str("new"), u32(4), u32(0o755))}, request{typ: typeMkdir, paths: []string{"new"}}},
	{"rmdir", packet{typeRmdir, 13, str("old")}, request{typ: typeRmdir, paths: []string{"old"}}},
	{"realpath", packet{typeRealpath, 14, str(".")}, request{typ: typeRealpath, paths: []string{"."}}},
	{"stat", packet{typeStat, 15, str("s")}, request{typ: typeStat, paths: []string{"s"}}},
	{"rename", packet{typeRename, 16, cat(str("a"), str("b"))}, request{typ: typeRename, paths: []string{"a", "b"}}},
	{"readlink", packet{typeReadlink, 17, str("l")}, request{typ: typeReadlink, paths: []string{"l"}}},
	{"symlink", packet{typeSymlink, 18, cat(str("t"), str("l"))}, request{typ: typeSymlink, paths: []string{"t", "l"}}},
	{"posix-rename", packet{typeExtended, 19, ext("posix-rename@openssh.com", str("a"), str("b"))}, request{typ: typeExtended, ext: "posix-rename@openssh.com", paths: []string{"a", "b"}}},
	{"hardlink", packet{typeExtended, 20, ext("hardlink@openssh.com", str("a"), str("b"))}, request{typ: typeExtended, ext: "hardlink@openssh.com", paths: []string{"a", "b"}}},
	{"statvfs", packet{typeExtended, 21, ext("statvfs@openssh.com", str("/"))}, request{typ: typeExtended, ext: "statvfs@openssh.com", paths: []string{"/"}}},
	{"expand-path", packet{typeExtended, 22, ext("expand-path@openssh.com", str("~/x"))}, request{typ: typeExtended, ext: "expand-path@openssh.com", paths: []string{"~/x"}}},
	{"lsetstat", packet{typeExtended, 23, ext("lsetstat@openssh.com", str("l"), attrs)}, request{typ: typeExtended, ext: "lsetstat@openssh.com", paths: []string{"l"}}},
	{"fstatvfs", packet{typeExtended, 24, ext("fstatvfs@openssh.com", str("h1"))}, request{typ: typeExtended, ext: "fstatvfs@openssh.com", handles: []string{"h1"}}},
	{"fsync", packet{typeExtended, 25, ext("fsync@openssh.com", str("h1"))}, request{typ: typeExtended, ext: "fsync@openssh.com", handles: []string{"h1"}}},
	{"copy-data", packet{typeExtended, 26, ext("copy-data", str("h1"), u64(0), u64(0), str("h2"), u64(0))}, request{typ: typeExtended, ext: "copy-data", handles: []string{"h1", "h2"}}},
	{"limits", packet{typeExtended, 27, ext("limits@openssh.com")}, request{typ: typeExtended, ext: "limits@openssh.com"}},
	{"home-directory", packet{typeExtended, 28, ext("home-directory", str("alice"))}, request{typ: typeExtended, ext: "home-directory"}},
	{"users-groups-by-id", packet{typeExtended, 29, ext("users-groups-by-id@openssh.com", str("\x00\x00\x00\x00"), str(""))}, request{typ: typeExtended, ext: "users-groups-by-id@openssh.com"}},
	{"unknown extension", packet{typeExtended, 30, ext("foo@example.com", str("/etc/x"), []byte{1, 2})}, request{typ: typeExtended, ext: "foo@example.com"}},
}

func TestParseRequestFields(t *testing.T) {
	for _, c := range requestCases {
		got, err := parseRequest(c.p)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}
}

// WRITE data is a slice of the packet body, not a copy.
func TestParseRequestNoCopy(t *testing.T) {
	body := cat(str("h1"), u64(0), str("hello"))
	r, err := parseRequest(packet{typ: typeWrite, id: 1, body: body})
	if err != nil || &r.data[0] != &body[len(body)-5] {
		t.Fatalf("WRITE data does not alias the body (%v)", err)
	}
}

func TestParseRequestMalformed(t *testing.T) {
	ext65 := cat(str("s"), u32(0x80000000), u32(65))
	for range 65 {
		ext65 = cat(ext65, str("k"), str("v"))
	}
	cases := []struct {
		name string
		p    packet
	}{
		{"string past the end", packet{typeStat, 1, cat(u32(100), []byte("abc"))}},
		{"trailing bytes", packet{typeStat, 1, cat(str("s"), []byte{0})}},
		{"extended attribute count 65", packet{typeSetstat, 1, ext65}},
		{"unknown attribute flag", packet{typeSetstat, 1, cat(str("s"), u32(0x10))}},
		{"cut attributes", packet{typeSetstat, 1, cat(str("s"), u32(1), u32(0))}},
		{"cut offset", packet{typeRead, 1, cat(str("h"), u32(0))}},
		{"empty open", packet{typeOpen, 1, nil}},
		{"unknown type 99", packet{99, 1, str("s")}},
		{"extended without a name", packet{typeExtended, 1, nil}},
		{"known extension with trailing bytes", packet{typeExtended, 1, ext("posix-rename@openssh.com", str("a"), str("b"), []byte{0})}},
		{"known extension cut", packet{typeExtended, 1, ext("copy-data", str("h1"), u64(0))}},
		// Ruling T4-b: an extension name never holds NUL or a control byte.
		{"extension name with NUL", packet{typeExtended, 1, ext("posix-rename@openssh.com\x00x", str("a"), str("b"))}},
		{"extension name with a control byte", packet{typeExtended, 1, ext("foo\x01@example.com")}},
		{"extension name with DEL", packet{typeExtended, 1, ext("foo\x7f")}},
	}
	for _, c := range cases {
		if _, err := parseRequest(c.p); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", c.name, err)
		}
	}
}

// Ruling G13: the client sends only request types 3–20 and EXTENDED.
func TestParseRequestTypes(t *testing.T) {
	valid := map[byte][]byte{}
	for _, c := range requestCases {
		valid[c.p.typ] = c.p.body
	}
	for typ := range 256 {
		b := byte(typ)
		body, ok := valid[b]
		allowed := b >= typeOpen && b <= typeSymlink || b == typeExtended
		if allowed != ok {
			t.Fatalf("type %d: allowed %v, but requestCases has a case: %v", b, allowed, ok)
		}
		if allowed {
			if _, err := parseRequest(packet{typ: b, id: 1, body: body}); err != nil {
				t.Errorf("type %d: %v", b, err)
			}
			continue
		}
		for _, body := range [][]byte{nil, str("s")} {
			if _, err := parseRequest(packet{typ: b, id: 1, body: body}); !errors.Is(err, ErrMalformed) {
				t.Errorf("type %d, body %x: %v, want ErrMalformed", b, body, err)
			}
		}
	}
}

// responseCases are the target replies OpenSSH sends, one per type.
var responseCases = []struct {
	name string
	p    packet
	want response
}{
	{"status", packet{typeStatus, 1, cat(u32(3), str("denied"), str("en"))}, response{status: 3, msg: "denied"}},
	{"handle", packet{typeHandle, 2, str("h")}, response{handle: "h"}},
	{"data", packet{typeData, 3, str("12345")}, response{data: []byte("12345")}},
	{"name", packet{typeName, 4, cat(u32(1), str("/home/a"), str("drwx------ a a /home/a"), attrs)}, response{names: []string{"/home/a"}}},
	{"name two", packet{typeName, 4, cat(u32(2), str("a"), str("-"), u32(0), str("b"), str("-"), u32(1), u64(3))}, response{names: []string{"a", "b"}}},
	{"attrs", packet{typeAttrs, 5, attrs}, response{}},
	{"extended reply", packet{typeExtendedReply, 6, []byte{1, 2, 3}}, response{data: []byte{1, 2, 3}}},
}

func TestParseResponse(t *testing.T) {
	for _, c := range responseCases {
		got, err := parseResponse(c.p)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}
	bad := []struct {
		name string
		p    packet
	}{
		{"name count 2^31, short body", packet{typeName, 1, cat(u32(1<<31), str("a"), str("-"), u32(0))}},
		{"status cut", packet{typeStatus, 1, u32(0)}},
		{"status trailing", packet{typeStatus, 1, cat(u32(0), str(""), str(""), []byte{0})}},
		{"data past the end", packet{typeData, 1, cat(u32(9), []byte{1})}},
		{"attrs unknown flag", packet{typeAttrs, 1, u32(0x20)}},
	}
	for _, c := range bad {
		if _, err := parseResponse(c.p); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", c.name, err)
		}
	}
}

// Ruling G13: the target sends only types 101–105 and EXTENDED_REPLY.
func TestParseResponseTypes(t *testing.T) {
	valid := map[byte][]byte{}
	for _, c := range responseCases {
		valid[c.p.typ] = c.p.body
	}
	allowedTypes := []byte{typeStatus, typeHandle, typeData, typeName, typeAttrs, typeExtendedReply}
	for typ := range 256 {
		b := byte(typ)
		body, ok := valid[b]
		allowed := slices.Contains(allowedTypes, b)
		if allowed != ok {
			t.Fatalf("type %d: allowed %v, but responseCases has a case: %v", b, allowed, ok)
		}
		if allowed {
			if _, err := parseResponse(packet{typ: b, id: 1, body: body}); err != nil {
				t.Errorf("type %d: %v", b, err)
			}
			continue
		}
		for _, body := range [][]byte{nil, cat(u32(0), str(""), str(""))} {
			if _, err := parseResponse(packet{typ: b, id: 1, body: body}); !errors.Is(err, ErrMalformed) {
				t.Errorf("type %d, body %x: %v, want ErrMalformed", b, body, err)
			}
		}
	}
	if r, _ := parseResponse(responseCases[2].p); !bytes.Equal(r.data, []byte("12345")) {
		t.Fatal("DATA payload lost")
	}
}
