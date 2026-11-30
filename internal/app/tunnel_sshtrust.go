package app

import (
	"context"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// sshTrust sets the SSH trust of orgID on out: the user CA keys, the host CA
// keys and the serials of revoked hosts. Org sets it outside its compile
// branch, so the deny-all snapshot carries it too.
func (t tunnelSnapshots) sshTrust(ctx context.Context, orgID uuid.UUID, out *gatewayv1.Snapshot) (err error) {
	// Creates the user CA on the first build, so the first snapshot already trusts it.
	if out.UserCaKeys, err = t.s.Identity.UserCAPublicKeys(ctx, orgID); err != nil {
		return err
	}
	// Never creates the host CA: an organization without hosts trusts none.
	if out.HostCaKeys, err = t.s.Identity.HostCAPublicKeys(ctx, orgID); err != nil {
		return err
	}
	out.RevokedHostSerials, err = t.s.Hosts.RevokedSerials(ctx, orgID)
	return err
}
