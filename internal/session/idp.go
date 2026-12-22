package session

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session/dbq"
)

// IdPConfig is the configuration of IdP: the addresses of the server and of
// the UI, without a "/" at the end, the box that seals the signing keys, and
// who may open a console and what its assertion tells about them.
type IdPConfig struct { //nolint:revive // name fixed by contract
	PublicURL, WebURL string
	Box               *secretbox.Box
	Access            ConsoleAccess
	Users             ConsoleUsers
}

// IdP is the SAML identity provider: every organization has its own
// addresses and its own signing key.
type IdP struct { //nolint:revive // name fixed by contract
	pool *pgxpool.Pool
	cfg  IdPConfig
}

// NewIdP returns the identity provider over the database of s.
func NewIdP(s *Service, cfg IdPConfig) *IdP { //nolint:revive // name fixed by contract
	return &IdP{pool: s.pool, cfg: cfg}
}

// IdPInfo is what a service provider needs to trust an organization's
// identity provider. CertPEM is the certificate of the key that signs, until
// CertNotAfter; NextCertPEM that of the next key, "" without one.
type IdPInfo struct { //nolint:revive // name fixed by contract
	EntityID, SSOURL, MetadataURL string
	CertPEM, NextCertPEM          string
	CertNotAfter                  time.Time
}

// Info is the identity provider of p's organization; the first call makes
// its key. Owners and admins only, never an agent.
func (i *IdP) Info(ctx context.Context, p principal.Principal) (IdPInfo, error) {
	if p.IsAgent() || !p.Manager() {
		return IdPInfo{}, apperr.ErrPermissionDenied
	}
	row, err := i.ensureKey(ctx, p.OrgID)
	if err != nil {
		return IdPInfo{}, err
	}
	return i.info(row)
}

// info is the IdPInfo of the stored key row.
func (i *IdP) info(row dbq.SamlIdpKey) (IdPInfo, error) {
	cert, err := certOf(row.CertPem)
	if err != nil {
		return IdPInfo{}, err
	}
	info := IdPInfo{EntityID: i.address(row.OrgID, "metadata"), SSOURL: i.address(row.OrgID, "sso"),
		MetadataURL: i.address(row.OrgID, "metadata"), CertPEM: row.CertPem, CertNotAfter: cert.NotAfter}
	if row.NextCertPem != nil {
		info.NextCertPEM = *row.NextCertPem
	}
	return info, nil
}

// address is the public address of page of orgID's identity provider. The
// one of the metadata is its entity ID too.
func (i *IdP) address(orgID uuid.UUID, page string) string {
	return i.cfg.PublicURL + "/saml/" + orgID.String() + "/" + page
}
