package tunnel

import (
	"slices"
	"strings"
)

// maxRefusedCommand is the byte bound of RecordDenialRequest.command, which
// the store of an agent's denial checks again.
const maxRefusedCommand = 1024

// storable is s as the database takes it: neither text nor jsonb holds a NUL,
// so each one of a refusal's texts becomes U+FFFD.
func storable(s string) string { return strings.ReplaceAll(s, "\x00", "\uFFFD") }

// storableAll is storable of each value of v, in a copy.
func storableAll(v []string) []string {
	out := slices.Clone(v)
	for i := range out {
		out[i] = storable(out[i])
	}
	return out
}

// storableCommand is storable of s, cut to maxRefusedCommand bytes without a
// rune cut in half: U+FFFD takes three bytes for one.
func storableCommand(s string) string {
	s = storable(s)
	return strings.ToValidUTF8(s[:min(maxRefusedCommand, len(s))], "")
}
