//go:build upgrade

package upgrade

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/secretbox"
)

// testKey is a throwaway WERBOT_SECRET_KEY of its own for every b.
func testKey(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }

// setKeys sets the installation keys for the servers that start from now on.
func (s *stand) setKeys(current string, previous ...string) {
	s.env["WERBOT_SECRET_KEY"], s.env["WERBOT_SECRET_KEY_PREVIOUS"] = current, strings.Join(previous, ",")
}

// box seals and opens with the installation keys that a server started now gets.
func (s *stand) box(t testing.TB) *secretbox.Box {
	t.Helper()
	keys := []string{cmp.Or(s.env["WERBOT_SECRET_KEY"], secretKey)}
	if v := s.env["WERBOT_SECRET_KEY_PREVIOUS"]; v != "" {
		keys = append(keys, strings.Split(v, ",")...)
	}
	return boxOf(t, keys...)
}

// boxOf seals with the first of keys and opens with all of them.
func boxOf(t testing.TB, keys ...string) *secretbox.Box {
	t.Helper()
	raw := make([][]byte, len(keys))
	for i, key := range keys {
		var err error
		raw[i], err = base64.StdEncoding.DecodeString(key)
		require.NoError(t, err)
	}
	box, err := secretbox.New(raw[0], raw[1:])
	require.NoError(t, err)
	return box
}
