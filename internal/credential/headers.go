package credential

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/werbot/werbot/internal/connector/mcp"
)

// maxHeaderPairs bounds the pairs of a headers credential.
const maxHeaderPairs = 32

// headerNameRe is an HTTP token (RFC 9110) of at most 128 bytes.
var headerNameRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")

// Header names (lowercase) and prefixes a headers credential may not set:
// the gateway owns the transport, the MCP protocol and its own headers.
var (
	reservedHeaders = []string{"host", "content-length", "content-type", "transfer-encoding", "connection",
		"upgrade", "te", "trailer", "keep-alive", "mcp-protocol-version"}
	reservedHeaderPrefixes = []string{"proxy-", "mcp-", "x-werbot-"}
)

// checkHeaders validates a headers credential: one JSON object of 1–32
// string pairs, at most 8192 bytes, each name once in any case. The errors
// never echo a value.
func checkHeaders(v []byte) error {
	if len(v) > mcp.MaxHeadersCredential {
		return invalid("headers are longer than 8192 bytes")
	}
	pairs, err := headerPairs(v)
	if err != nil {
		return err
	}
	if len(pairs) == 0 || len(pairs) > maxHeaderPairs {
		return invalid("headers must have 1 to 32 entries")
	}
	seen := make(map[string]bool, len(pairs))
	for _, p := range pairs {
		lower := strings.ToLower(p[0])
		if err := checkHeader(p[0], lower, p[1]); err != nil {
			return err
		}
		if seen[lower] {
			return invalid("a header name repeats")
		}
		seen[lower] = true
	}
	return nil
}

// headerPairs decodes v as one JSON object of strings, keeping repeated
// names that a map would merge.
func headerPairs(v []byte) ([][2]string, error) {
	bad := invalid("headers must be a JSON object of strings")
	d := json.NewDecoder(bytes.NewReader(v))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, bad
	}
	var pairs [][2]string
	for d.More() {
		name, err := d.Token()
		var value *string
		if err != nil || d.Decode(&value) != nil || value == nil {
			return nil, bad
		}
		pairs = append(pairs, [2]string{name.(string), *value})
	}
	if _, err := d.Token(); err != nil {
		return nil, bad
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, bad // data after the object
	}
	return pairs, nil
}

// checkHeader validates one pair; lower is name in lowercase.
func checkHeader(name, lower, value string) error {
	if !headerNameRe.MatchString(name) {
		return invalid("a header name is not a token of 1 to 128 characters")
	}
	if slices.Contains(reservedHeaders, lower) || slices.ContainsFunc(reservedHeaderPrefixes, func(p string) bool { return strings.HasPrefix(lower, p) }) {
		return invalid("header " + name + " is not allowed")
	}
	if !httpguts.ValidHeaderFieldValue(value) {
		return invalid("header " + name + " has a control character in its value")
	}
	return nil
}
