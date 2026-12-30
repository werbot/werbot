package recstore

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// parseID reads a UUID in its canonical form; the nil UUID is none.
func parseID(s string) (uuid.UUID, bool) {
	id, err := uuid.Parse(s)
	return id, err == nil && id != uuid.Nil && id.String() == s
}

// ParseKey reads the organization and the recording of an object key from its
// last three segments <org>/<session>/<file>.
func ParseKey(key string) (orgID, sessionID uuid.UUID, ok bool) {
	parts := strings.Split(key, "/")
	n := len(parts)
	if n < 3 || parts[n-1] == "" {
		return uuid.Nil, uuid.Nil, false
	}
	orgID, okOrg := parseID(parts[n-3])
	sessionID, okSession := parseID(parts[n-2])
	if !okOrg || !okSession {
		return uuid.Nil, uuid.Nil, false
	}
	return orgID, sessionID, true
}

// objectKey is prefix+key, refused unless it is a clean relative path.
func objectKey(prefix, key string) (string, error) {
	full := prefix + key
	if key == "." || !fs.ValidPath(key) || !fs.ValidPath(full) {
		return "", fmt.Errorf("recstore: invalid object key %q", full)
	}
	return full, nil
}

// deletablePrefix is base+prefix for DeletePrefix: a clean path ending in "/"
// that names an organization, so that no call reaches the objects of another.
// org is the first one it names.
func deletablePrefix(base, prefix string) (full string, org uuid.UUID, err error) {
	rest, ok := strings.CutSuffix(prefix, "/")
	parts := strings.Split(rest, "/")
	i := slices.IndexFunc(parts, func(s string) bool { _, isID := parseID(s); return isID })
	if !ok || i < 0 || !fs.ValidPath(rest) || !fs.ValidPath(base+rest) || (base != "" && !strings.HasSuffix(base, "/")) {
		return "", uuid.Nil, fmt.Errorf("recstore: refusing to delete the prefix %q", base+prefix)
	}
	org, _ = parseID(parts[i])
	return base + prefix, org, nil
}
