package inventory

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// Bounds of the PEM inputs and of the domain, repeated in gateway.proto and
// in the CHECK of gateway.apps_domain (migration 01000).
const (
	maxAppsCertPEM = 64 << 10
	maxAppsKeyPEM  = 16 << 10
	maxAppsDomain  = 253
)

var appsDomainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// SetAppsDomainInput is a pool's apps domain with the PEM certificate chain
// (leaf first) and private key of the wildcard certificate that covers it.
type SetAppsDomainInput struct {
	GatewayID uuid.UUID
	Domain    string
	CertPEM   []byte
	KeyPEM    []byte
}

// AppsTLS is what a gateway of a pool serves apps with.
type AppsTLS struct {
	Domain   string
	CertPEM  []byte
	KeyPEM   []byte
	NotAfter time.Time
}

// parseAppsCert checks that certPEM (a chain, leaf first) and keyPEM are a
// pair, that the leaf covers *.<domain> and has not expired at now, and
// returns the DER chain of the pair, leaf first (only these are stored,
// never the submitted PEM) and the leaf's expiry. Errors are
// ErrInvalidArgument and never carry the key.
func parseAppsCert(domain string, certPEM, keyPEM []byte, now time.Time) (chain [][]byte, notAfter time.Time, err error) {
	switch {
	case len(domain) > maxAppsDomain || !appsDomainRe.MatchString(domain):
		return nil, time.Time{}, invalid("invalid apps domain")
	case len(certPEM) > maxAppsCertPEM:
		return nil, time.Time{}, invalid("certificate is too large")
	case len(keyPEM) > maxAppsKeyPEM:
		return nil, time.Time{}, invalid("key is too large")
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, time.Time{}, invalid("certificate and key do not match")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, time.Time{}, invalid("certificate and key do not match")
	}
	if !slices.ContainsFunc(leaf.DNSNames, func(n string) bool { return strings.EqualFold(n, "*."+domain) }) {
		return nil, time.Time{}, invalid("certificate does not cover *.%s", domain)
	}
	if now.After(leaf.NotAfter) {
		return nil, time.Time{}, invalid("certificate has expired")
	}
	return pair.Certificate, leaf.NotAfter, nil
}

// SetAppsDomain sets the apps domain of a pool of the caller's organization
// with its wildcard certificate; the key is sealed. Owners and admins only.
func (g *Gateways) SetAppsDomain(ctx context.Context, in SetAppsDomainInput) (Gateway, error) {
	p, err := gatewayAdmin(ctx)
	if err != nil {
		return Gateway{}, err
	}
	chain, notAfter, err := parseAppsCert(in.Domain, in.CertPEM, in.KeyPEM, time.Now())
	if err != nil {
		return Gateway{}, err
	}
	// Before the transaction: a wait for the key holds no connection and no lock.
	ct, keyID, err := g.keys.Seal(ctx, p.OrgID, in.KeyPEM)
	if err != nil {
		return Gateway{}, err
	}
	var row poolRow
	err = g.admin(ctx, func(p principal.Principal, st *dbq.Queries, tx pgx.Tx) error {
		q := dbq.New(tx)
		n, err := q.SetGatewayAppsDomain(ctx, dbq.SetGatewayAppsDomainParams{AppsDomain: in.Domain, ID: in.GatewayID, OrgID: p.OrgID})
		if err != nil {
			return err
		}
		if n == 0 {
			return errGatewayNotFound
		}
		if err := q.UpsertGatewayTLSCert(ctx, dbq.UpsertGatewayTLSCertParams{GatewayID: in.GatewayID, OrgID: p.OrgID,
			CertPem: chainPEM(chain), KeyCiphertext: ct, KeyID: keyID, NotAfter: notAfter}); err != nil {
			return err
		}
		sum := sha256.Sum256(chain[0])
		if err := userActor(ctx, p).audit(ctx, tx, p.OrgID, "gateway.apps_domain.set", "gateway", in.GatewayID, map[string]any{
			"gateway_id": in.GatewayID.String(), "domain": in.Domain, "not_after": notAfter.UTC().Format(time.RFC3339),
			"cert_sha256": hex.EncodeToString(sum[:])}); err != nil {
			return err
		}
		row, err = readPool(ctx, st, tx, p.OrgID, in.GatewayID)
		return err
	})
	if err != nil {
		return Gateway{}, err
	}
	out, _ := g.gatewayView(ctx, row) // the update is done: a key not read now only leaves HostKey empty
	return out, nil
}

// chainPEM is the DER chain as CERTIFICATE blocks.
func chainPEM(chain [][]byte) string {
	var b []byte
	for _, der := range chain {
		b = append(b, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return string(b)
}

// DeleteAppsCert removes the certificate of a pool and clears its apps
// domain. Owners and admins only.
func (g *Gateways) DeleteAppsCert(ctx context.Context, gatewayID uuid.UUID) error {
	return g.admin(ctx, func(p principal.Principal, _ *dbq.Queries, tx pgx.Tx) error {
		q := dbq.New(tx)
		n, err := q.SetGatewayAppsDomain(ctx, dbq.SetGatewayAppsDomainParams{AppsDomain: "", ID: gatewayID, OrgID: p.OrgID})
		if err != nil {
			return err
		}
		if n == 0 {
			return errGatewayNotFound
		}
		if err := q.DeleteGatewayTLSCert(ctx, dbq.DeleteGatewayTLSCertParams{GatewayID: gatewayID, OrgID: p.OrgID}); err != nil {
			return err
		}
		return userActor(ctx, p).audit(ctx, tx, p.OrgID, "gateway.apps_domain.set", "gateway", gatewayID,
			map[string]any{"gateway_id": gatewayID.String(), "domain": ""})
	})
}

// AppsTLS returns the domain, certificate and opened key of a pool of orgID,
// for its gateway instances (the tunnel). A pool of another organization is
// ErrNotFound; a pool without a certificate is ErrFailedPrecondition.
func (g *Gateways) AppsTLS(ctx context.Context, orgID, gatewayID uuid.UUID) (AppsTLS, error) {
	var row dbq.GatewayAppsTLSRow
	err := dbx.InOrg(ctx, g.pool, orgID, uuid.Nil, func(tx pgx.Tx) (err error) {
		row, err = dbq.New(tx).GatewayAppsTLS(ctx, dbq.GatewayAppsTLSParams{ID: gatewayID, OrgID: orgID})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return AppsTLS{}, errGatewayNotFound
	}
	if err != nil {
		return AppsTLS{}, err
	}
	if row.CertPem == nil || row.KeyID == nil || row.AppsDomain == "" {
		return AppsTLS{}, fmt.Errorf("%w: apps domain is not configured", apperr.ErrFailedPrecondition)
	}
	key, err := g.keys.Open(ctx, orgID, row.KeyCiphertext, *row.KeyID)
	if err != nil {
		return AppsTLS{}, err
	}
	return AppsTLS{Domain: row.AppsDomain, CertPEM: []byte(*row.CertPem), KeyPEM: key, NotAfter: *row.NotAfter}, nil
}

// appsInfo is the apps domain and certificate expiry of a pool.
type appsInfo struct {
	domain   string
	notAfter *time.Time
}

// loadApps is the apps domain and certificate expiry of every pool of orgID.
func loadApps(ctx context.Context, tx pgx.Tx, orgID uuid.UUID) (map[uuid.UUID]appsInfo, error) {
	rows, err := dbq.New(tx).ListGatewayApps(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]appsInfo, len(rows))
	for _, r := range rows {
		out[r.ID] = appsInfo{domain: r.AppsDomain, notAfter: r.NotAfter}
	}
	return out, nil
}

// poolRow is the stored row of a pool with its apps fields.
type poolRow struct {
	dbq.ListGatewaysRow
	apps appsInfo
}

// readPool is the row of pool id of orgID.
func readPool(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID, id uuid.UUID) (poolRow, error) {
	rows, err := st.ListGateways(ctx, orgID)
	if err != nil {
		return poolRow{}, err
	}
	i := slices.IndexFunc(rows, func(r dbq.ListGatewaysRow) bool { return r.ID == id })
	if i < 0 {
		return poolRow{}, errGatewayNotFound
	}
	apps, err := loadApps(ctx, tx, orgID)
	return poolRow{rows[i], apps[id]}, err
}

// gatewayView is toGateway with the apps fields of r.
func (g *Gateways) gatewayView(ctx context.Context, r poolRow) (Gateway, error) {
	gw, err := g.toGateway(ctx, r.ListGatewaysRow)
	gw.AppsDomain, gw.AppsCertNotAfter = r.apps.domain, r.apps.notAfter
	return gw, err
}
