package sshtest

import (
	"slices"
	"sync"
	"testing"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// caTrust is what a CA target presents and trusts; SetCA changes it for
// new connections.
type caTrust struct {
	mu         sync.Mutex
	hostKey    gossh.Signer
	certSigner gossh.Signer // the host certificate's signer; nil: the bare key only
	userCAs    []gossh.PublicKey
}

// StartCATarget starts a target like sshd with HostCertificate and
// TrustedUserCAKeys: it offers the host key hostKey and, unless hostCert is
// nil, also hostCert (the client picks by its algorithms). It logs in only a
// user certificate of one of userCAs with the user among its principals,
// and sends every certificate it accepts to Certs. Commands and forwarding
// are those of StartTarget.
func StartCATarget(t testing.TB, hostKey gossh.Signer, hostCert *gossh.Certificate, userCAs []gossh.PublicKey) *Target {
	t.Helper()
	tg := &Target{
		HostKey: hostKey.PublicKey(), Events: make(chan string, 64), Certs: make(chan *gossh.Certificate, 64),
		exec: run, ca: &caTrust{hostKey: hostKey},
	}
	tg.SetCA(hostCert, userCAs)
	srv := tg.server(hostKey)
	srv.ServerConfigCallback = tg.ca.config
	srv.PublicKeyHandler = tg.acceptCert
	tg.start(t, srv)
	return tg
}

// SetCA replaces the host certificate (nil: none) and the user CAs of a CA
// target for new connections. hostCert must certify the target's host key.
func (tg *Target) SetCA(hostCert *gossh.Certificate, userCAs []gossh.PublicKey) {
	var signer gossh.Signer
	if hostCert != nil {
		var err error
		if signer, err = gossh.NewCertSigner(hostCert, tg.ca.hostKey); err != nil {
			panic("sshtest: the host certificate does not certify the host key: " + err.Error())
		}
	}
	tg.ca.mu.Lock()
	defer tg.ca.mu.Unlock()
	tg.ca.certSigner, tg.ca.userCAs = signer, slices.Clone(userCAs)
}

// config is a connection's server config with the current host certificate;
// gliderlabs adds the bare host key.
func (c *caTrust) config(ssh.Context) *gossh.ServerConfig {
	cfg := &gossh.ServerConfig{}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.certSigner != nil {
		cfg.AddHostKey(c.certSigner)
	}
	return cfg
}

// trusts reports whether key is one of the current user CAs.
func (c *caTrust) trusts(key gossh.PublicKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.userCAs, func(ca gossh.PublicKey) bool { return ssh.KeysEqual(ca, key) })
}

// acceptCert accepts a valid user certificate of a trusted CA for the user.
func (tg *Target) acceptCert(ctx ssh.Context, key ssh.PublicKey) bool {
	cert, ok := key.(*gossh.Certificate)
	if !ok || cert.CertType != gossh.UserCert || !tg.ca.trusts(cert.SignatureKey) {
		return false
	}
	if err := (&gossh.CertChecker{}).CheckCert(ctx.User(), cert); err != nil {
		return false
	}
	select {
	case tg.Certs <- cert:
	default:
	}
	return true
}
