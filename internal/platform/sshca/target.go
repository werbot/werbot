package sshca

import (
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

// Lifetimes of the certificates the gateway presents to targets and targets
// present to the gateway.
const (
	TargetCertTTL = 5 * time.Minute
	HostCertTTL   = 30 * 24 * time.Hour
)

// renewDomain separates the host renewal payload from any other signed data.
const renewDomain = "werbot-host-renew@werbot.com"

// TargetOptions are the per-resource permissions of a target certificate.
type TargetOptions struct {
	PortForwarding bool
}

// SignTarget issues the per-session user certificate the gateway logs in to
// a target with: the single principal login, valid from now-ClockSkew to
// now+TargetCertTTL, permit-pty and, with opts.PortForwarding,
// permit-port-forwarding; no critical options.
func SignTarget(ca ssh.Signer, pub ssh.PublicKey, login, keyID string, serial uint64, opts TargetOptions, now time.Time) (*ssh.Certificate, error) {
	if login == "" {
		return nil, errors.New("sshca: empty login")
	}
	ext := map[string]string{"permit-pty": ""}
	if opts.PortForwarding {
		ext["permit-port-forwarding"] = ""
	}
	return sign(ca, &ssh.Certificate{
		Key:             pub,
		Serial:          serial,
		CertType:        ssh.UserCert,
		KeyId:           keyID,
		ValidPrincipals: []string{login},
		ValidAfter:      uint64(now.Add(-ClockSkew).Unix()),    //nolint:gosec // unix time after 1970
		ValidBefore:     uint64(now.Add(TargetCertTTL).Unix()), //nolint:gosec // unix time after 1970
		Permissions:     ssh.Permissions{Extensions: ext},
	})
}

// SignHost issues a host certificate for pub with the given principals,
// valid from now-ClockSkew to now+HostCertTTL, keyed by the key fingerprint.
func SignHost(ca ssh.Signer, pub ssh.PublicKey, principals []string, serial uint64, now time.Time) (*ssh.Certificate, error) {
	if len(principals) == 0 {
		return nil, errors.New("sshca: empty principals")
	}
	return sign(ca, &ssh.Certificate{
		Key:             pub,
		Serial:          serial,
		CertType:        ssh.HostCert,
		KeyId:           ssh.FingerprintSHA256(pub),
		ValidPrincipals: principals,
		ValidAfter:      uint64(now.Add(-ClockSkew).Unix()),  //nolint:gosec // unix time after 1970
		ValidBefore:     uint64(now.Add(HostCertTTL).Unix()), //nolint:gosec // unix time after 1970
	})
}

func sign(ca ssh.Signer, cert *ssh.Certificate) (*ssh.Certificate, error) {
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		return nil, fmt.Errorf("sshca: sign: %w", err)
	}
	return cert, nil
}

// RenewPayload is the data a host signs with its host key to renew its
// certificate: the domain, the host id and the server's nonce, NUL-separated.
func RenewPayload(hostID uuid.UUID, nonce []byte) []byte {
	return append([]byte(renewDomain+"\x00"+hostID.String()+"\x00"), nonce...)
}
