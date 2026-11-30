package inventory

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/apperr"
)

// errCARotated: a CA rotation started or finished between signing and the
// transaction; the signed certificate is discarded and the client retries.
var errCARotated = fmt.Errorf("CA rotation changed; retry: %w", apperr.ErrUnavailable)

// caKeyLines is the current key and, while rotating, the next one.
func caKeyLines(pub string, next *string) []string {
	if next == nil {
		return []string{pub}
	}
	return []string{pub, *next}
}

// checkCAs share-locks the organization's CAs and refuses a certificate or
// CA keys that no longer match them: the host CA signs with its next key
// while rotating, else with its current one (Ruling T4-a). The lock keeps a
// rotation from starting or finishing until the caller commits.
func checkCAs(ctx context.Context, st Store, orgID uuid.UUID, cert *ssh.Certificate, target, host []string) error {
	rows, err := st.LockOrgCAs(ctx, orgID)
	if err != nil {
		return err
	}
	keys := map[string][]string{}
	for _, r := range rows {
		keys[r.Purpose] = caKeyLines(r.PublicKey, r.NextPublicKey)
	}
	h := keys["host"]
	if len(h) == 0 || !slices.Equal(keys["target"], target) || !slices.Equal(h, host) {
		return errCARotated
	}
	signer, _, _, _, err := ssh.ParseAuthorizedKey([]byte(h[len(h)-1]))
	if err != nil || !bytes.Equal(signer.Marshal(), cert.SignatureKey.Marshal()) {
		return errCARotated
	}
	return nil
}
