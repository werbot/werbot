// Package hostagent enrolls this SSH host with a Werbot server: it fetches a
// host certificate and the organization's target CA, wires both into sshd
// and renews them. It runs on the host as root and knows only the server API.
package hostagent

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/crypto/ssh"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// Paths on the host.
const (
	Dir               = "/etc/ssh/werbot"
	HostKeyPath       = "/etc/ssh/ssh_host_ed25519_key"
	DefaultSSHDConfig = "/etc/ssh/sshd_config"
	UnitDir           = "/etc/systemd/system"
	IncludeLine       = "Include " + confFile
)

const (
	targetCAFile = Dir + "/target_ca.pub"
	certFile     = Dir + "/ssh_host_ed25519_key-cert.pub"
	confFile     = Dir + "/sshd_werbot.conf"
	stateFile    = Dir + "/host.json"
	maxToken     = 4096
)

// sshdConf is sshd_werbot.conf.
const sshdConf = "# Managed by werbot host enroll. Do not edit.\n" +
	"TrustedUserCAKeys " + targetCAFile + "\n" +
	"HostCertificate " + certFile + "\n"

var errServerScheme = errors.New("--server must use https")

// Env is the host the agent works on, so tests can replace it.
type Env struct {
	Root       string                                                                 // "" is "/"; files live at filepath.Join(Root, path), configs and commands name paths without Root
	Run        func(ctx context.Context, name string, args ...string) ([]byte, error) // nil runs the command and returns its combined output
	HTTP       *http.Client                                                           // nil is a client with a 30 s timeout
	Out        io.Writer                                                              // nil discards
	Hostname   func() (string, error)                                                 // nil is os.Hostname
	Addrs      func() ([]net.Addr, error)                                             // nil is net.InterfaceAddrs
	Executable string                                                                 // "" is os.Executable()
}

// EnrollOptions are the flags of werbot host enroll.
type EnrollOptions struct {
	Server     string
	Token      io.Reader // the join token, read up to maxToken bytes and trimmed
	Principals []string  // exactly these principals when set; nil is the FQDN, the hostname and the addresses
	Register   *Register // nil: no ssh resource is registered
	SSHDConfig string    // "" is DefaultSSHDConfig
	NoRestart  bool      // print a hint instead of reloading sshd
}

// Register asks the server to register an ssh resource for the host.
type Register struct {
	Name, Login, PoolID string
	Labels              map[string]string
}

// State is host.json: what renew and status need after enroll.
type State struct {
	Server     string   `json:"server"`
	HostID     string   `json:"host_id"`
	Principals []string `json:"principals"`
	HostCAKeys []string `json:"host_ca_keys"`
	SSHDConfig string   `json:"sshd_config"`
	NoRestart  bool     `json:"no_restart"`
}

// Enroll enrolls the host with a join token. It checks sshd before calling
// the server and writes nothing when any step up to the API answer fails;
// a config sshd -t refuses after the edit is rolled back byte for byte.
func Enroll(ctx context.Context, env Env, o EnrollOptions) error {
	server, err := checkServer(o.Server)
	if err != nil {
		return err
	}
	token, err := readToken(o.Token)
	if err != nil {
		return err
	}
	cfg := cmp.Or(o.SSHDConfig, DefaultSSHDConfig)
	if err := preflight(ctx, env, cfg); err != nil {
		return err
	}
	req, hostKey, err := enrollRequest(ctx, env, token, o)
	if err != nil {
		return err
	}
	res, err := env.client(server).Enroll(ctx, connect.NewRequest(req))
	if err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	st := State{Server: server, HostID: res.Msg.GetHostId(), Principals: req.GetPrincipals(),
		HostCAKeys: res.Msg.GetHostCaKeys(), SSHDConfig: cfg, NoRestart: o.NoRestart}
	files, err := hostFiles(st, hostKey, res.Msg.GetHostCertificates(), res.Msg.GetTargetCaKeys())
	if err != nil {
		return err
	}
	if err := install(ctx, env, cfg, append(files, file{confFile, []byte(sshdConf), 0o644}), true); err != nil {
		return err
	}
	// The files stay when the reload fails: sshd -t accepted them (R6).
	reloadErr := reload(ctx, env, o.NoRestart)
	fmt.Fprintf(env.out(), "Enrolled host %s\n", st.HostID)
	// A failed reload must not skip the timer, or nothing renews the certificate.
	if err := installTimer(ctx, env); err != nil {
		return errors.Join(reloadErr, err)
	}
	return reloadErr
}

// enrollRequest builds the Enroll request from the host key and names.
func enrollRequest(ctx context.Context, env Env, token string, o EnrollOptions) (*werbotv1.HostServiceEnrollRequest, string, error) {
	signer, err := hostSigner(env)
	if err != nil {
		return nil, "", err
	}
	hostname, err := env.hostname()
	if err != nil {
		return nil, "", fmt.Errorf("hostname: %w", err)
	}
	var addrs []net.Addr
	if addrs, err = env.addrs(); err != nil {
		return nil, "", fmt.Errorf("addresses: %w", err)
	}
	fqdn, err := env.run(ctx, "hostname", "-f")
	if err != nil {
		fqdn = nil // no FQDN is not an error; the output is an error text then
	}
	names := principals(o.Principals, strings.TrimSpace(string(fqdn)), hostname, addrs)
	// The signature proves possession of the host key and binds it to this request.
	sig, err := signer.Sign(rand.Reader, sshca.EnrollPayload(token, hostname, names, signer.PublicKey()))
	if err != nil {
		return nil, "", fmt.Errorf("sign enrollment: %w", err)
	}
	hostKey := sshca.AuthorizedKey(signer.PublicKey())
	req := &werbotv1.HostServiceEnrollRequest{Token: token, Hostname: hostname, HostKeys: []string{hostKey},
		Principals: names, Signature: ssh.Marshal(sig)}
	if r := o.Register; r != nil {
		req.Register = &werbotv1.HostRegister{Name: r.Name, Login: r.Login, PoolId: r.PoolID, Labels: r.Labels}
	}
	return req, hostKey, nil
}

// principals are exactly extra when given (Ruling T9-a); otherwise the FQDN,
// the hostname and every address except loopback and link-local ones, minus
// loopback names. Empty names and repeats are dropped.
func principals(extra []string, fqdn, hostname string, addrs []net.Addr) []string {
	if len(extra) > 0 {
		return uniq(extra)
	}
	out := []string{fqdn, hostname}
	for _, a := range addrs {
		var ip net.IP
		switch a := a.(type) {
		case *net.IPNet:
			ip = a.IP
		case *net.IPAddr:
			ip = a.IP
		}
		if ip != nil && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			out = append(out, ip.String())
		}
	}
	return uniq(slices.DeleteFunc(out, func(p string) bool { return loopback(p) || strings.HasPrefix(p, "localhost.") }))
}

// uniq drops empty names and repeats, keeping the order.
func uniq(names []string) []string {
	var out []string
	for _, p := range names {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// checkServer accepts https URLs and http URLs of a loopback host.
func checkServer(server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil || u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname()))) {
		return "", errServerScheme
	}
	return strings.TrimRight(server, "/"), nil
}

func loopback(host string) bool {
	ip, err := netip.ParseAddr(host)
	return host == "localhost" || (err == nil && ip.IsLoopback())
}

// readToken reads and trims the join token; it never appears in an error.
func readToken(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("join token is empty")
	}
	b, err := io.ReadAll(io.LimitReader(r, maxToken+1))
	if err != nil {
		return "", fmt.Errorf("read join token: %w", err)
	}
	token := strings.TrimSpace(string(b))
	switch {
	case token == "":
		return "", errors.New("join token is empty")
	case len(token) > maxToken:
		return "", errors.New("join token is too long")
	}
	return token, nil
}

func (e Env) path(p string) string { return filepath.Join(cmp.Or(e.Root, "/"), p) }

func (e Env) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if e.Run != nil {
		return e.Run(ctx, name, args...)
	}
	return exec.CommandContext(ctx, name, args...).CombinedOutput() //nolint:gosec // fixed binaries, every value is one argv entry
}

func (e Env) client(server string) werbotv1connect.HostServiceClient {
	hc := e.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return werbotv1connect.NewHostServiceClient(hc, server)
}

func (e Env) out() io.Writer {
	if e.Out == nil {
		return io.Discard
	}
	return e.Out
}

func (e Env) hostname() (string, error) {
	if e.Hostname != nil {
		return e.Hostname()
	}
	return os.Hostname()
}

func (e Env) addrs() ([]net.Addr, error) {
	if e.Addrs != nil {
		return e.Addrs()
	}
	return net.InterfaceAddrs()
}

func (e Env) executable() (string, error) {
	if e.Executable != "" {
		return e.Executable, nil
	}
	return os.Executable()
}
