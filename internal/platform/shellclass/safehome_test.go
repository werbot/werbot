package shellclass

import "testing"

// TestSafeHome: only an absolute clean home without control characters,
// invalid UTF-8 or glob bytes can stand in for "~" in path rules (Ruling G7).
func TestSafeHome(t *testing.T) {
	for _, home := range []string{"/home/a", "/", "/srv/data-1", "/home/ä"} {
		if !SafeHome(home) {
			t.Errorf("SafeHome(%q) = false, want true", home)
		}
	}
	unsafe := []string{
		"", "~", "home/a", "./a", // not absolute (an unexpanded "~" included)
		"/home/a/", "/home/../a", "/home/./a", "//home", // not clean
		"/home/a\x00", "/home/\x01a", "/home/a\x7f", "/home/a\u0085", // control characters
		"/home/\xffa", // invalid UTF-8
	}
	for _, c := range globMeta {
		unsafe = append(unsafe, "/home/a"+string(c)+"b")
	}
	for _, home := range unsafe {
		if SafeHome(home) {
			t.Errorf("SafeHome(%q) = true, want false", home)
		}
	}
}
