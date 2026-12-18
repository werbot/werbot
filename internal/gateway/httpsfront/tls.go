package httpsfront

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
)

// TLSState is the apps domain of the pool, the web address of Werbot and the
// pool certificate with its key in PEM.
type TLSState struct {
	Domain, WebURL  string
	CertPEM, KeyPEM []byte
}

// certState is a loaded TLSState.
type certState struct {
	domain, webURL string
	cert           *tls.Certificate
}

// The errors of a load never carry the PEM they were given.
var (
	errNoDomain = errors.New("apps domain is not set")
	errBadPair  = errors.New("apps certificate and key do not form a pair")
	errNoCert   = errors.New("no apps certificate")
)

// parseState loads s.
func parseState(s TLSState) (*certState, error) {
	if s.Domain == "" {
		return nil, errNoDomain
	}
	pair, err := tls.X509KeyPair(s.CertPEM, s.KeyPEM)
	if err != nil {
		return nil, errBadPair
	}
	return &certState{domain: strings.ToLower(s.Domain), webURL: strings.TrimSuffix(s.WebURL, "/"), cert: &pair}, nil
}

// refreshCert fetches and loads the state; on failure the previous one stays.
func (f *Front) refreshCert(ctx context.Context) {
	s, err := f.ctl.TLS(ctx)
	var st *certState
	if err == nil {
		st, err = parseState(s)
	}
	if err != nil {
		f.log.Warn("https front: apps certificate not loaded, the previous one stays", "err", err)
		return
	}
	f.cert.Store(st)
}

// getCertificate serves the loaded certificate. The handshake that finds the
// state older than CertRefresh fetches it again; concurrent ones keep the
// current one meanwhile.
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
	return st.cert, nil
}
