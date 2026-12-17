package inventory

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Host is an enrolled SSH host.
type Host struct {
	ID                                       uuid.UUID
	Hostname                                 string
	Principals                               []string
	HostKeyFingerprint                       string
	CertSerial                               uint64 // kept across renewals
	CertExpiresAt, LastRenewedAt, EnrolledAt time.Time
	CAGeneration                             int
	ResourceID                               *uuid.UUID
	RevokedAt                                *time.Time
	RenewPending                             bool // a CA rotates and the host was not renewed since it started
}

func toHost(r dbq.ListSSHHostsRow) Host {
	return Host{ID: r.ID, Hostname: r.Hostname, Principals: r.Principals, HostKeyFingerprint: r.HostKeyFingerprint,
		CertSerial: uint64(r.CertSerial), CertExpiresAt: r.CertExpiresAt, LastRenewedAt: r.LastRenewedAt, //nolint:gosec // serial > 0
		EnrolledAt: r.EnrolledAt, CAGeneration: int(r.CaGeneration), ResourceID: r.ResourceID, RevokedAt: r.RevokedAt,
		RenewPending: r.RenewPending}
}

// List returns the hosts of p's organization, oldest first.
func (h *Hosts) List(ctx context.Context, p principal.Principal) ([]Host, error) {
	var out []Host
	err := h.admin(ctx, p, func(st *dbq.Queries, _ pgx.Tx) error {
		rows, err := st.ListSSHHosts(ctx, p.OrgID)
		for _, r := range rows {
			out = append(out, toHost(r))
		}
		return err
	})
	return out, err
}

// Revoke revokes every certificate of a host: its serial goes to the gateway
// snapshot, and the host can neither renew nor enroll again. Revoking twice
// keeps the first time and audits only the first.
func (h *Hosts) Revoke(ctx context.Context, p principal.Principal, id uuid.UUID) error {
	return h.admin(ctx, p, func(st *dbq.Queries, tx pgx.Tx) error {
		row, err := st.RevokeSSHHost(ctx, dbq.RevokeSSHHostParams{ID: id, OrgID: p.OrgID})
		if errors.Is(err, pgx.ErrNoRows) {
			return errHostNotFound
		}
		if err != nil || !row.RevokedNow {
			return err
		}
		// The serial is a string: 63 bits do not fit a JSON number's exact range.
		return userActor(ctx, p).audit(ctx, tx, p.OrgID, "host.revoke", "ssh_host", id,
			map[string]any{"host_id": id.String(), "serial": strconv.FormatInt(row.CertSerial, 10)})
	})
}

// RevokedSerials returns the serials of the organization's revoked hosts
// whose last certificate has not expired, ascending, for the gateway snapshot.
func (h *Hosts) RevokedSerials(ctx context.Context, orgID uuid.UUID) ([]uint64, error) {
	var serials []int64
	err := dbx.ReadInOrg(h.pool, orgID, uuid.Nil, func(r *dbx.Read) (err error) {
		serials, err = newStore(r).RevokedSSHHostSerials(ctx, orgID)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]uint64, len(serials))
	for i, s := range serials {
		out[i] = uint64(s) //nolint:gosec // serial > 0
	}
	return out, nil
}
