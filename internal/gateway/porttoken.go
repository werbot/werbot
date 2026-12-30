package gateway

import (
	"errors"
	"fmt"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/sshdgram"
)

// PortToken is an optional Connector interface: a stream session to it opens
// only when the SSH connection said, for that resource, that the client's local
// port asks for a token (sshdgram.LocalTokenSign, sent by werbot connect). Any
// other local port, ssh -L included, is open to every user of that computer.
type PortToken interface{ NeedsPortToken() }

// errNoPortToken refuses a stream without the word PortToken asks for.
var errNoPortToken = errors.New("the local port asks for no token")

// portTokenMissing reports whether r is a stream to res of c without that word.
func portTokenMissing(c Connector, r OpenRequest, res Resource) bool {
	_, needs := c.(PortToken)
	return needs && r.Kind == KindStream && r.portToken != res.ID
}

// portTokenKey holds the uuid.UUID of the resource whose local port the
// connection said asks for a token.
type portTokenKey struct{}

// keepPortToken keeps the word of a resource request for id, the resource it
// was answered for; any other payload says nothing.
func keepPortToken(ctx ssh.Context, payload []byte, id uuid.UUID) {
	if string(payload) == sshdgram.LocalTokenSign {
		ctx.SetValue(portTokenKey{}, id)
	}
}

// portTokenReason is the Denial.reason of errNoPortToken; "" for any other error.
func portTokenReason(err error) string {
	if errors.Is(err, errNoPortToken) {
		return "local_token_required"
	}
	return ""
}

// portTokenText is the user text of errNoPortToken; "" for any other error.
func portTokenText(err error, resource string) string {
	if !errors.Is(err, errNoPortToken) {
		return ""
	}
	return fmt.Sprintf("Resource %s takes no open port: use werbot connect %[1]s (for a cluster also werbot kube login %[1]s)", resource)
}
