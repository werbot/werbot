package sshconnector

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"time"

	gossh "golang.org/x/crypto/ssh"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
)

// tofuHostKeyAlgos are the host key algorithms of a TOFU resource: the
// x/crypto v0.60 default order without the certificate algorithms, so a host
// that also has a host certificate keeps offering the key pinned before.
var tofuHostKeyAlgos = []string{
	gossh.KeyAlgoECDSA256, gossh.KeyAlgoECDSA384, gossh.KeyAlgoECDSA521, gossh.KeyAlgoRSASHA256, gossh.KeyAlgoRSASHA512,
	gossh.KeyAlgoRSA, gossh.KeyAlgoED25519, gossh.KeyAlgoMLDSA44, gossh.KeyAlgoMLDSA65, gossh.KeyAlgoMLDSA87,
	gossh.KeyAlgoMLDSA44Ed25519,
}

// clientConfig builds the client config of session s to the resource cfg.
// An ssh_ca credential signs in with a certificate the server signs for a
// key pair made here; the private key stays in the returned config. With
// host_cert_required the host key must be a host certificate
// (s.CheckHostCert), else it goes to s.PinKey (trust on first use through the
// server). Errors never carry the secret.
func clientConfig(ctx context.Context, s *gateway.Session, cfg *sshv1.Config, timeout time.Duration) (*gossh.ClientConfig, error) {
	login := targetLogin(cfg, s)
	auth, err := authMethod(ctx, s, login)
	if err != nil {
		return nil, err
	}
	c := &gossh.ClientConfig{User: login, Auth: []gossh.AuthMethod{auth}, Timeout: timeout}
	if !cfg.GetHostCertRequired() {
		c.HostKeyAlgorithms = tofuHostKeyAlgos
		c.HostKeyCallback = func(_ string, _ net.Addr, key gossh.PublicKey) error { return s.PinKey(key.Type(), key.Marshal()) }
		return c, nil
	}
	if s.CheckHostCert == nil {
		return nil, errors.New("ssh: host_cert_required needs a host certificate check")
	}
	// HostKeyAlgorithms stays the library default: certificates first, a
	// bare key reaches CheckHostCert and is refused there.
	c.HostKeyCallback = func(addr string, _ net.Addr, key gossh.PublicKey) error { return s.CheckHostCert(addr, key.Marshal()) }
	return c, nil
}

// targetLogin is the login at the target: an agent's ssh_ca session uses
// agent_login when the resource sets one, every other session login.
func targetLogin(cfg *sshv1.Config, s *gateway.Session) string {
	if connector.CredentialKind(s.Secret.Kind) == connector.CredentialSSHCA && s.User.Agent != nil && cfg.GetAgentLogin() != "" {
		return cfg.GetAgentLogin()
	}
	return cfg.GetLogin()
}

// authMethod is the client authentication of the session's credential.
func authMethod(ctx context.Context, s *gateway.Session, login string) (gossh.AuthMethod, error) {
	sec := s.Secret
	if connector.CredentialKind(sec.Kind) == connector.CredentialSSHCA { // stores no value
		return certAuth(ctx, s.SignCert, login)
	}
	if len(sec.Value) == 0 {
		return nil, errors.New("ssh: empty credential")
	}
	switch connector.CredentialKind(sec.Kind) {
	case connector.CredentialPassword:
		return gossh.Password(string(sec.Value)), nil
	case connector.CredentialPrivateKey:
		signer, err := gossh.ParsePrivateKey(sec.Value)
		if err != nil {
			return nil, fmt.Errorf("ssh: parse private key: %w", err)
		}
		return gossh.PublicKeys(signer), nil
	default:
		return nil, fmt.Errorf("ssh: credential kind %q is not supported", sec.Kind)
	}
}

// certAuth makes a session key pair, has sign certify its public key for
// login and signs in with that certificate. Only the public key leaves; a
// certificate for any other key is refused before the target sees it.
func certAuth(ctx context.Context, sign func(ctx context.Context, login string, publicKey []byte) ([]byte, error), login string) (gossh.AuthMethod, error) {
	if sign == nil {
		return nil, errors.New("ssh: ssh_ca requires certificate signing")
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("ssh: session key: %w", err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		return nil, fmt.Errorf("ssh: session key: %w", err)
	}
	pub := signer.PublicKey().Marshal()
	raw, err := sign(ctx, login, pub)
	if err != nil {
		return nil, fmt.Errorf("ssh: sign the session key: %w", err)
	}
	key, err := gossh.ParsePublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("ssh: session certificate: %w", err)
	}
	cert, ok := key.(*gossh.Certificate)
	if !ok {
		return nil, errors.New("ssh: session certificate: not a certificate")
	}
	if !bytes.Equal(cert.Key.Marshal(), pub) {
		return nil, errors.New("ssh: certificate does not match the session key")
	}
	certSigner, err := gossh.NewCertSigner(cert, signer)
	if err != nil {
		return nil, fmt.Errorf("ssh: session certificate: %w", err)
	}
	return gossh.PublicKeys(certSigner), nil
}
