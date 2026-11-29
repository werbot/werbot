package redis

import (
	"errors"
	"strings"

	"github.com/tidwall/redcon"
)

var errText = errors.New("redis: invalid command text (unbalanced quotes or NUL byte)")

// FormatArgs writes args as one redis-cli line: an argument of bytes
// 0x21-0x7E without ", ' and \ stays as it is; any other argument is
// double-quoted with \" \\ \n \r \t and \xHH escapes; an empty one is "".
// SplitArgs(FormatArgs(args)) equals args for every byte value.
func FormatArgs(args [][]byte) string {
	n := len(args)
	for _, a := range args {
		n += len(a) + 2
	}
	var b strings.Builder
	b.Grow(n)
	for i, a := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		if plain(a) {
			b.Write(a)
		} else {
			quote(&b, a)
		}
	}
	return b.String()
}

func plain(a []byte) bool {
	if len(a) == 0 {
		return false
	}
	for _, c := range a {
		if c < 0x21 || c > 0x7e || c == '"' || c == '\'' || c == '\\' {
			return false
		}
	}
	return true
}

func quote(b *strings.Builder, a []byte) {
	const hex = "0123456789abcdef"
	b.WriteByte('"')
	for _, c := range a {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c > 0x7e:
			b.Write([]byte{'\\', 'x', hex[c>>4], hex[c&0xf]})
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
}

// SplitArgs splits a redis-cli line into arguments the way redis-cli does
// (sdssplitargs): double quotes with \xHH, \n, \r, \t, \b, \a and \<c>
// escapes, single quotes with \' only, a closing quote followed by a space
// or the end. An unbalanced quote or a NUL byte is an error.
func SplitArgs(s string) ([][]byte, error) {
	var args [][]byte
	for i := skipSpace(s, 0); i < len(s); i = skipSpace(s, i) {
		a, next, err := scanArg(s, i, []byte{})
		if err != nil {
			return nil, err
		}
		args = append(args, a)
		i = next
	}
	return args, nil
}

// isSpace is C isspace: the separators between arguments.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

func skipSpace(s string, i int) int {
	for i < len(s) && isSpace(s[i]) {
		i++
	}
	return i
}

// scanArg appends the argument that starts at s[i] (not a space) to dst and
// returns it with the index after it.
func scanArg(s string, i int, dst []byte) ([]byte, int, error) {
	for ; i < len(s); i++ {
		switch c := s[i]; c {
		case ' ', '\n', '\r', '\t':
			return dst, i, nil
		case 0:
			return nil, 0, errText
		case '"':
			return scanDouble(s, i+1, dst)
		case '\'':
			return scanSingle(s, i+1, dst)
		default:
			dst = append(dst, c)
		}
	}
	return dst, i, nil
}

// closeQuote checks that the quote at s[i] ends the argument.
func closeQuote(s string, i int, dst []byte) ([]byte, int, error) {
	if i+1 < len(s) && !isSpace(s[i+1]) {
		return nil, 0, errText
	}
	return dst, i + 1, nil
}

func scanDouble(s string, i int, dst []byte) ([]byte, int, error) {
	for ; i < len(s); i++ {
		switch c := s[i]; {
		case c == 0:
			return nil, 0, errText
		case c == '"':
			return closeQuote(s, i, dst)
		case c == '\\' && i+1 < len(s) && s[i+1] != 0:
			var b byte
			b, i = unescape(s, i)
			dst = append(dst, b)
		default:
			dst = append(dst, c)
		}
	}
	return nil, 0, errText
}

// unescape decodes the escape at s[i] (a backslash with a byte after it) and
// returns the byte and the index of its last character.
func unescape(s string, i int) (byte, int) {
	if s[i+1] == 'x' && i+3 < len(s) && isHex(s[i+2]) && isHex(s[i+3]) {
		return unhex(s[i+2])<<4 | unhex(s[i+3]), i + 3
	}
	switch c := s[i+1]; c {
	case 'n':
		return '\n', i + 1
	case 'r':
		return '\r', i + 1
	case 't':
		return '\t', i + 1
	case 'b':
		return '\b', i + 1
	case 'a':
		return '\a', i + 1
	default:
		return c, i + 1
	}
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c <= 'F':
		return c - 'A' + 10
	default:
		return c - 'a' + 10
	}
}

func scanSingle(s string, i int, dst []byte) ([]byte, int, error) {
	for ; i < len(s); i++ {
		switch c := s[i]; {
		case c == 0:
			return nil, 0, errText
		case c == '\\' && i+1 < len(s) && s[i+1] == '\'':
			dst = append(dst, '\'')
			i++
		case c == '\'':
			return closeQuote(s, i, dst)
		default:
			dst = append(dst, c)
		}
	}
	return nil, 0, errText
}

// AppendCommand appends the canonical RESP of args to dst: an array of
// bulk strings (Ruling G4).
func AppendCommand(dst []byte, args [][]byte) []byte {
	dst = redcon.AppendArray(dst, len(args))
	for _, a := range args {
		dst = redcon.AppendBulk(dst, a)
	}
	return dst
}
