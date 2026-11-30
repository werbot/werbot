package hostagent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// statusWarn is how close to its end Status reports a certificate as an error.
const statusWarn = 7 * 24 * time.Hour

// Renew renews the host certificate with a signature of the host key over
// the server's nonce, then reinstalls the certificate, the target CA keys and
// host.json; an API error changes nothing on disk.
func Renew(ctx context.Context, env Env) error {
	st, err := loadState(env)
	if err != nil {
		return err
	}
	signer, err := hostSigner(env)
	if err != nil {
		return err
	}
	res, err := renew(ctx, env, st, signer)
	if err != nil {
		return err
	}
	st.HostCAKeys = res.GetHostCaKeys()
	files, err := hostFiles(st, keyLine(signer.PublicKey()), res.GetHostCertificates(), res.GetTargetCaKeys())
	if err != nil {
		return err
	}
	if err := install(ctx, env, cmp.Or(st.SSHDConfig, DefaultSSHDConfig), files, false); err != nil {
		return err
	}
	if err := reload(ctx, env, st.NoRestart); err != nil {
		return err
	}
	fmt.Fprintf(env.out(), "Renewed the certificate of host %s\n", st.HostID)
	return nil
}

// hostSigner reads the ed25519 host private key; only signatures made with
// it leave the host.
func hostSigner(env Env) (ssh.Signer, error) {
	key, err := os.ReadFile(env.path(HostKeyPath))
	if err != nil {
		return nil, fmt.Errorf("read host key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err == nil && signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
		err = errors.New("not an ssh-ed25519 key")
	}
	if err != nil {
		return nil, fmt.Errorf("host key %s: %w", HostKeyPath, err)
	}
	return signer, nil
}

// renew runs BeginRenew and Renew for the host of st.
func renew(ctx context.Context, env Env, st State, signer ssh.Signer) (*werbotv1.HostServiceRenewResponse, error) {
	server, err := checkServer(st.Server)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(st.HostID)
	if err != nil {
		return nil, fmt.Errorf("host.json: host_id: %w", err)
	}
	c := env.client(server)
	begin, err := c.BeginRenew(ctx, connect.NewRequest(&werbotv1.HostServiceBeginRenewRequest{HostId: st.HostID}))
	if err != nil {
		return nil, fmt.Errorf("renew: %w", err)
	}
	nonce := begin.Msg.GetNonce()
	sig, err := signer.Sign(rand.Reader, sshca.RenewPayload(id, nonce))
	if err != nil {
		return nil, fmt.Errorf("sign renewal: %w", err)
	}
	res, err := c.Renew(ctx, connect.NewRequest(&werbotv1.HostServiceRenewRequest{
		HostId: st.HostID, Nonce: nonce, Signature: ssh.Marshal(sig), HostKey: keyLine(signer.PublicKey()),
	}))
	if err != nil {
		return nil, fmt.Errorf("renew: %w", err)
	}
	return res.Msg, nil
}

// Status prints the enrolled host and its certificate; a missing
// certificate or one that ends within 7 days is an error.
func Status(env Env) error {
	st, err := loadState(env)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(env.path(certFile))
	if err != nil {
		return fmt.Errorf("read host certificate: %w", err)
	}
	key, err := parseKey(string(b))
	cert, ok := key.(*ssh.Certificate)
	if err != nil || !ok {
		return fmt.Errorf("%s is not a certificate", certFile)
	}
	until := time.Unix(int64(min(cert.ValidBefore, math.MaxInt64)), 0)
	fmt.Fprintf(env.out(), "Host:        %s\nServer:      %s\nPrincipals:  %s\nCertificate: serial %d, valid until %s\n",
		st.HostID, st.Server, strings.Join(cert.ValidPrincipals, ", "), cert.Serial, until.Format(time.RFC3339))
	switch left := time.Until(until); {
	case left <= 0:
		return fmt.Errorf("certificate expired at %s", until.Format(time.RFC3339))
	case left < statusWarn:
		return fmt.Errorf("certificate expires in %s", left.Round(time.Minute))
	}
	return nil
}

// hostFiles are the files an API answer installs: the target CA keys, the
// host certificate (which must be for hostKey) and host.json.
func hostFiles(st State, hostKey string, certs, targets []string) ([]file, error) {
	if len(certs) == 0 || len(targets) == 0 {
		return nil, errors.New("the server returned no host certificate or no target CA key")
	}
	key, err := parseKey(certs[0])
	cert, ok := key.(*ssh.Certificate)
	if err != nil || !ok || cert.CertType != ssh.HostCert {
		return nil, errors.New("the server returned an invalid host certificate")
	}
	if keyLine(cert.Key) != hostKey {
		return nil, errors.New("the server returned a certificate for another key")
	}
	ca, err := caKeys(targets)
	if err != nil {
		return nil, err
	}
	state, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return nil, err
	}
	return []file{
		{targetCAFile, []byte(ca), 0o644},
		{certFile, []byte(keyLine(cert) + "\n"), 0o644},
		{stateFile, append(state, '\n'), 0o600},
	}, nil
}

// caKeys is target_ca.pub: one plain key per line, re-marshalled, so an
// answer cannot add sshd directives or trust a certificate as a CA.
func caKeys(targets []string) (string, error) {
	var b strings.Builder
	for _, t := range targets {
		k, err := parseKey(t)
		if _, isCert := k.(*ssh.Certificate); err == nil && isCert {
			err = errors.New("a certificate, not a key")
		}
		if err != nil {
			return "", fmt.Errorf("the server returned an invalid target CA key: %w", err)
		}
		b.WriteString(keyLine(k) + "\n")
	}
	return b.String(), nil
}

func loadState(env Env) (State, error) {
	var st State
	b, err := os.ReadFile(env.path(stateFile))
	if err != nil {
		return st, fmt.Errorf("not enrolled: %w", err)
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("%s: %w", stateFile, err)
	}
	return st, nil
}

// parseKey parses exactly one authorized_keys line without options.
func parseKey(s string) (ssh.PublicKey, error) {
	key, _, opts, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil {
		return nil, err
	}
	if len(opts) > 0 || len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("expected one key without options")
	}
	return key, nil
}

// keyLine is the authorized_keys line of k without a comment.
func keyLine(k ssh.PublicKey) string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) }
