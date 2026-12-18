package httpsfront

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
)

// TLSState is the apps domain of the pool, the web address of Werbot and the
// pool certificate with its key.
type TLSState struct {
	Domain, WebURL string
	Cert           tls.Certificate
}

// certState is a loaded TLSState.
type certState struct {
	domain, webURL string
	cert           *tls.Certificate
}

var (
	errNoDomain = errors.New("apps domain is not set")
	errNoCert   = errors.New("no apps certificate")
	// errServerName: a handshake whose server name is no app of the domain.
	errServerName = errors.New("server name is not under the apps domain")
)

// loadState checks s and loads it.
func loadState(s TLSState) (*certState, error) {
	if s.Domain == "" {
		return nil, errNoDomain
	}
	if len(s.Cert.Certificate) == 0 || s.Cert.PrivateKey == nil {
		return nil, errNoCert
	}
	c := s.Cert
	return &certState{domain: strings.ToLower(s.Domain), webURL: strings.TrimSuffix(s.WebURL, "/"), cert: &c}, nil
}

// refreshCert fetches and loads the state within certTimeout; on failure the
// previous one stays and the next load runs after CertRetry.
func (f *Front) refreshCert(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, f.certTimeout)
	defer cancel()
	s, err := f.ctl.TLS(ctx)
	var st *certState
	if err == nil {
		st, err = loadState(s)
	}
	f.logCert(err)
	if err != nil {
		f.certMu.Lock()
		f.certNext = f.now().Add(CertRetry)
		f.certMu.Unlock()
		return
	}
	f.cert.Store(st)
}

// logCert logs a change of the load result: once when loads start to fail
// or fail another way, once when they work again.
func (f *Front) logCert(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	f.certMu.Lock()
	changed := msg != f.certErr
	f.certErr = msg
	f.certMu.Unlock()
	switch {
	case !changed:
	case err != nil:
		f.log.Warn("https front: apps certificate not loaded, the previous one stays", "err", err)
	default:
		f.log.Info("https front: apps certificate loaded")
	}
}

// getCertificate serves the loaded certificate to a server name one label
// under the apps domain; any other name, or none, fails the handshake. The
// handshake that finds the state due fetches it again; concurrent ones keep
// the current one meanwhile.
func (f *Front) getCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	f.certMu.Lock()
	now := f.now()
	due := !now.Before(f.certNext)
	if due {
		f.certNext = now.Add(CertRefresh)
	}
	f.certMu.Unlock()
	if due {
		f.refreshCert(hello.Context())
	}
	st := f.cert.Load()
	if st == nil {
		return nil, errNoCert
	}
	if _, ok := appLabel(hello.ServerName, st.domain); !ok {
		return nil, errServerName
	}
	return st.cert, nil
}
