package gateway

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"

	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/kubernetes"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/gateway/mask"
)

// values are the values of the credential as it is stored: each header value
// of a headers credential (a JSON object of strings), those of a basic or
// cookie credential by httpValues, of a kubeconfig by kubeconfigValues, else the
// whole value; none when it is empty.
func (s Secret) values() [][]byte {
	if out, ok := httpValues(connector.CredentialKind(s.Kind), s.Value); ok {
		return out
	}
	if connector.CredentialKind(s.Kind) == connector.CredentialKubeconfig {
		if out := kubeconfigValues(s.Value); out != nil {
			return out
		}
	}
	var pairs map[string]string
	if s.Kind == "headers" && json.Unmarshal(s.Value, &pairs) == nil {
		out := make([][]byte, 0, len(pairs))
		for _, v := range pairs {
			if v != "" {
				out = append(out, []byte(v))
			}
		}
		return out
	}
	if len(s.Value) == 0 {
		return nil
	}
	return [][]byte{s.Value}
}

// kubeconfigValues are the token of the kubeconfig v, or its client key in
// base64, as the file has it, and decoded, without the white space at the ends;
// nil for one that cannot be read. The certificate is public.
func kubeconfigValues(v []byte) [][]byte {
	auth, err := kubernetes.ParseKubeconfig(v)
	switch {
	case err != nil:
		return nil
	case auth.Token != "":
		return [][]byte{[]byte(auth.Token)}
	}
	return [][]byte{[]byte(base64.StdEncoding.EncodeToString(auth.KeyPEM)), bytes.TrimSpace(auth.KeyPEM)}
}

// sentRedactor is redactSent for the hook of the querylog, which asks several
// times a line: it reads the values once for each credential the session has, for
// to read a kubeconfig with an RSA key takes 0.15 ms.
func (s *Session) sentRedactor() func(text string) string {
	var mu sync.Mutex
	var of, prior []byte // the credentials values are of
	var values [][]byte
	return func(text string) string {
		mu.Lock()
		// A refetch changes both, and a line may come between.
		if values == nil || !bytes.Equal(of, s.Secret.Value) || !bytes.Equal(prior, s.prior.Value) {
			of, prior = s.Secret.Value, s.prior.Value
			values = s.valuesFrom(mask.MinSecretLen)
		}
		vs := values
		mu.Unlock()
		return redact(text, s.Secret.Kind, vs)
	}
}

// usable refuses a value of a kind the connectors parse (key, certificate,
// headers, basic, cookie, kubeconfig) that does not parse; the resolver never passes the error on.
func usable(kind string, v []byte) error {
	var err error
	switch connector.CredentialKind(kind) {
	case connector.CredentialPrivateKey:
		_, err = gossh.ParseRawPrivateKey(v)
	case connector.CredentialClientCert:
		_, err = tls.X509KeyPair(v, v)
	case connector.CredentialHeaders:
		var h map[string]string
		if err = json.Unmarshal(v, &h); err == nil && len(h) == 0 {
			err = errors.New("no headers")
		}
	case connector.CredentialBasic:
		_, err = site.ParseBasic(v)
	case connector.CredentialCookie:
		_, err = site.ParseCookie(v)
	case connector.CredentialKubeconfig:
		_, err = kubernetes.ParseKubeconfig(v)
	}
	return err
}
