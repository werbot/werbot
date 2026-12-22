package credential

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/secrets"
)

// WorkloadCertTTL is the lifetime of a workload client certificate.
const WorkloadCertTTL = time.Hour

// maxCSR bounds a certificate request, like the tunnel API.
const maxCSR = 4096

// workloadCAYears is the lifetime of an organization's workload CA; phase 4
// has no rotation.
const workloadCAYears = 10

// ErrWorkloadKey refuses a CSR whose key is not ECDSA P-256.
var ErrWorkloadKey = fmt.Errorf("workload key must be ECDSA P-256: %w", apperr.ErrInvalidArgument)

var errBadCSR = fmt.Errorf("workload certificate request is invalid: %w", apperr.ErrInvalidArgument)

// workloadCA is an organization's CA with its opened key.
type workloadCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// WorkloadCA returns the PEM certificate of the workload CA of p's
// organization, creating it on first use (workload_ca.create by p). It
// never opens the CA key.
func (s *Service) WorkloadCA(ctx context.Context, p principal.Principal) ([]byte, error) {
	row, err := s.workloadCA(ctx, p.OrgID, auditlog.Event{ActorUserID: &p.UserID, ActorKind: "user"})
	if err != nil {
		return nil, err
	}
	return []byte(row.CertPem), nil
}

// IssueWorkloadCert signs csrDER for a gateway instance of poolID for store
// storeID of orgID, whose method logs in with a certificate: the leaf names
// the pool (CN), the organization (O) and the instance (OU), whatever the
// CSR's subject, and is a client certificate valid for WorkloadCertTTL. A
// first use creates the CA (workload_ca.create by the gateway); an issue is
// not audited.
func (s *Service) IssueWorkloadCert(ctx context.Context, orgID, poolID, instanceID, storeID uuid.UUID, csrDER []byte, now time.Time) ([]byte, time.Time, error) {
	if _, err := s.poolStore(ctx, orgID, poolID, storeID, secrets.MaterialCert); err != nil {
		return nil, time.Time{}, err
	}
	pub, err := csrKey(csrDER)
	if err != nil {
		return nil, time.Time{}, err
	}
	row, err := s.workloadCA(ctx, orgID, auditlog.Event{ActorKind: "gateway"})
	if err != nil {
		return nil, time.Time{}, err
	}
	ca, err := s.openCA(ctx, orgID, row)
	if err != nil {
		return nil, time.Time{}, err
	}
	now = now.Truncate(time.Second) // a certificate holds whole seconds; exp is its NotAfter
	tpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject: pkix.Name{CommonName: "gateway:" + poolID.String(), Organization: []string{"werbot:" + orgID.String()},
			OrganizationalUnit: []string{instanceID.String()}},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(WorkloadCertTTL),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, pub, ca.key)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("credential: sign workload certificate: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), tpl.NotAfter, nil
}

// csrKey is the P-256 key of a CSR of at most maxCSR bytes whose signature holds.
func csrKey(der []byte) (*ecdsa.PublicKey, error) {
	if len(der) > maxCSR {
		return nil, errBadCSR
	}
	req, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, errBadCSR
	}
	pub, ok := req.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, ErrWorkloadKey
	}
	if req.CheckSignature() != nil {
		return nil, errBadCSR
	}
	return pub, nil
}

// workloadCA reads the CA of orgID, creating it first when there is none:
// a concurrent first use inserts nothing and reads the winner's row, and
// only the insert is audited, by actor. The key stays sealed.
func (s *Service) workloadCA(ctx context.Context, orgID uuid.UUID, actor auditlog.Event) (dbq.GetWorkloadCARow, error) {
	var row dbq.GetWorkloadCARow
	err := s.tx(ctx, orgID, func(st *dbq.Queries, tx pgx.Tx) (err error) {
		if row, err = st.GetWorkloadCA(ctx, orgID); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := s.createCA(ctx, st, tx, orgID, actor); err != nil {
			return err
		}
		row, err = st.GetWorkloadCA(ctx, orgID)
		return err
	})
	return row, err
}

// createCA inserts a new CA of orgID unless one exists by now and audits the insert.
func (s *Service) createCA(ctx context.Context, st *dbq.Queries, tx pgx.Tx, orgID uuid.UUID, actor auditlog.Event) error {
	certPEM, keyDER, err := newCA(orgID, time.Now())
	if err != nil {
		return err
	}
	ct, keyID, err := s.seal(ctx, orgID, keyDER)
	clear(keyDER)
	if err != nil {
		return err
	}
	n, err := st.InsertWorkloadCA(ctx, dbq.InsertWorkloadCAParams{OrgID: orgID, CertPem: string(certPEM), Ciphertext: ct, KeyID: keyID})
	if err != nil || n == 0 {
		return err
	}
	actor.OrgID, actor.Action, actor.TargetType, actor.TargetID = &orgID, "workload_ca.create", "workload_ca", orgID.String()
	actor.IP, actor.Data = clientip.From(ctx), map[string]any{"org_id": orgID.String()}
	return auditlog.Write(ctx, tx, actor)
}

// newCA is a self-signed P-256 CA of orgID valid for workloadCAYears and
// its PKCS#8 key.
func newCA(orgID uuid.UUID, now time.Time) (certPEM, keyDER []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("credential: workload ca key: %w", err)
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: "werbot workload CA", Organization: []string{"werbot:" + orgID.String()}},
		NotBefore:    now.Add(-time.Minute), NotAfter: now.AddDate(workloadCAYears, 0, 0),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("credential: workload ca: %w", err)
	}
	if keyDER, err = x509.MarshalPKCS8PrivateKey(key); err != nil {
		return nil, nil, fmt.Errorf("credential: workload ca key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyDER, nil
}

// openCA parses the stored CA of orgID and opens its key.
func (s *Service) openCA(ctx context.Context, orgID uuid.UUID, row dbq.GetWorkloadCARow) (workloadCA, error) {
	b, _ := pem.Decode([]byte(row.CertPem))
	if b == nil {
		return workloadCA{}, errors.New("credential: workload ca certificate")
	}
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return workloadCA{}, fmt.Errorf("credential: workload ca certificate: %w", err)
	}
	der, err := s.open(ctx, orgID, row.Ciphertext, row.KeyID)
	if err != nil {
		return workloadCA{}, err
	}
	defer clear(der)
	key, err := x509.ParsePKCS8PrivateKey(der)
	ec, ok := key.(*ecdsa.PrivateKey)
	if err != nil || !ok {
		return workloadCA{}, errors.New("credential: workload ca key")
	}
	return workloadCA{cert: cert, key: ec}, nil
}

// serial is a random 128-bit certificate serial.
func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128)) // crypto/rand.Reader never fails
	return n
}
