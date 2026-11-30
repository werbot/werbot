package credential

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// errBadState is every state the callback refuses: unreadable, tampered,
// expired or of another user or organization.
var errBadState = errors.New("invalid or expired authorization state")

// upstreamState is the authorization request a callback completes. It is
// sealed into the state parameter, never stored, so any replica opens it.
// Besides the request it carries the requested scope, whether the
// authorization server sends iss (RFC 9207) and the client authentication
// of the code exchange.
type upstreamState struct {
	Org           uuid.UUID `json:"org"`
	User          uuid.UUID `json:"user"`
	Resource      uuid.UUID `json:"resource"`
	Verifier      string    `json:"verifier"`
	ClientID      string    `json:"client_id"`
	Issuer        string    `json:"issuer"`
	TokenEndpoint string    `json:"token_endpoint"`
	Exp           int64     `json:"exp"`
	Scope         string    `json:"scope,omitempty"`
	Iss           bool      `json:"iss,omitempty"`
	Auth          string    `json:"auth,omitempty"`
}

// sealState returns base64url(keyID) "." base64url(sealed JSON of st).
func sealState(box *secretbox.Box, st upstreamState) (string, error) {
	plain, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	sealed, keyID, err := box.Seal(plain)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(keyID)) + "." + enc.EncodeToString(sealed), nil
}

// openState opens a sealed state of p's user and organization that has not
// expired; any other state is errBadState.
func openState(box *secretbox.Box, raw string, p principal.Principal) (upstreamState, error) {
	enc := base64.RawURLEncoding
	k, c, ok := strings.Cut(raw, ".")
	keyID, err1 := enc.DecodeString(k)
	sealed, err2 := enc.DecodeString(c)
	if !ok || err1 != nil || err2 != nil {
		return upstreamState{}, errBadState
	}
	plain, err := box.Open(sealed, string(keyID))
	if err != nil {
		return upstreamState{}, errBadState
	}
	var st upstreamState
	if json.Unmarshal(plain, &st) != nil || st.User != p.UserID || st.Org != p.OrgID || !time.Now().Before(time.Unix(st.Exp, 0)) {
		return upstreamState{}, errBadState
	}
	return st, nil
}

// pkce returns a verifier of 32 random bytes and its S256 challenge.
func pkce() (verifier, challenge string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (crypto/rand, Go 1.24+)
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}
