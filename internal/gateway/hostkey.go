package gateway

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// pinKey pins the target host key that session id met through the server, unless the snapshot
// already carries it as the pinned key of res. Any other key, also one the
// snapshot does not know yet, goes to the server, which decides: a key that
// differs from the pinned one is refused there. ClearHostKey changes the
// snapshot, so the next connection pins anew.
func (p *Pipeline) pinKey(id uuid.UUID, res Resource, alg string, key []byte) error {
	if res.HostKeySHA256 != "" {
		if k, err := gossh.ParsePublicKey(key); err == nil && k.Type() == alg && gossh.FingerprintSHA256(k) == res.HostKeySHA256 {
			return nil
		}
	}
	return p.ctl.PinHostKey(p.stop, id, res.ID, alg, key)
}

// PinHostKey pins the target host key that session sessionID met on first use; a different pinned key is ErrHostKeyMismatch.
func (c *tunnelClient) PinHostKey(ctx context.Context, sessionID, resourceID uuid.UUID, alg string, key []byte) error {
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()
	_, err := c.conn.Load().rpc.PinHostKey(ctx, connect.NewRequest(&gatewayv1.PinHostKeyRequest{
		SessionId: sessionID.String(), ResourceId: resourceID.String(), Alg: alg, PublicKey: key,
	}))
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		return fmt.Errorf("%w: %w", ErrHostKeyMismatch, err)
	}
	return err
}
