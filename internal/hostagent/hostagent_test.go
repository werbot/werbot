package hostagent

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/sshca"
)

func TestEnrollWritesFiles(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{}))

	require.Len(t, a.hosts.enrolls, 1) // the fake verifies the EnrollPayload signature with the sent host key
	req := a.hosts.enrolls[0]
	assert.Equal(t, "wht_test", req.GetToken())
	assert.Equal(t, "web1", req.GetHostname())
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(a.file(t, HostKeyPath+".pub")))
	require.NoError(t, err)
	assert.Equal(t, []string{authorized(pub)}, req.GetHostKeys(), "the .pub key without its comment")
	assert.Equal(t, []string{"web1.example.com", "web1", "10.0.0.5", "2001:db8::5"}, req.GetPrincipals())
	assert.Nil(t, req.GetRegister())

	assert.Equal(t, a.hosts.targets[0]+"\n", a.file(t, Dir+"/target_ca.pub"))
	assert.Equal(t, os.FileMode(0o644), a.mode(t, Dir+"/target_ca.pub"))
	cert, _, _, _, err := ssh.ParseAuthorizedKey([]byte(a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub")))
	require.NoError(t, err)
	assert.Equal(t, req.GetPrincipals(), cert.(*ssh.Certificate).ValidPrincipals)
	assert.Equal(t, os.FileMode(0o644), a.mode(t, Dir+"/ssh_host_ed25519_key-cert.pub"))
	assert.Equal(t, "# Managed by werbot host enroll. Do not edit.\nTrustedUserCAKeys /etc/ssh/werbot/target_ca.pub\n"+
		"HostCertificate /etc/ssh/werbot/ssh_host_ed25519_key-cert.pub\n", a.file(t, Dir+"/sshd_werbot.conf"))
	assert.Equal(t, os.FileMode(0o644), a.mode(t, Dir+"/sshd_werbot.conf"))

	var st State
	require.NoError(t, json.Unmarshal([]byte(a.file(t, Dir+"/host.json")), &st))
	assert.Equal(t, State{Server: a.server, HostID: a.hosts.hostID.String(), Principals: req.GetPrincipals(),
		HostCAKeys: []string{authorized(a.hosts.ca.PublicKey())}, SSHDConfig: DefaultSSHDConfig}, st)
	assert.Equal(t, os.FileMode(0o600), a.mode(t, Dir+"/host.json"))

	assert.Equal(t, IncludeLine+"\n"+origConfig, a.file(t, DefaultSSHDConfig))
	assert.Equal(t, []string{sshdCheck, sshdDump, "hostname -f", sshdCheck, reloadSSHD, "systemctl --version",
		"systemctl daemon-reload", "systemctl enable --now werbot-host-renew.timer"}, a.run.calls)
	assert.Contains(t, a.out.String(), a.hosts.hostID.String())
}

func TestEnrollRegister(t *testing.T) {
	a := newAgent(t)
	reg := &Register{Name: "web1", Login: "deploy", PoolID: "6f1c1f5e-1c55-4c0c-9a4e-0e1b2f3a4b5c", Labels: map[string]string{"env": "prod"}}
	require.NoError(t, a.enroll(t, EnrollOptions{Register: reg}))
	r := a.hosts.enrolls[0].GetRegister()
	require.NotNil(t, r)
	assert.Equal(t, []string{"web1", "deploy", reg.PoolID}, []string{r.GetName(), r.GetLogin(), r.GetPoolId()})
	assert.Equal(t, reg.Labels, r.GetLabels())
}

func TestEnrollPrincipalsFlag(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{Principals: []string{"ssh.example.com", "web1", "ssh.example.com"}}))
	assert.Equal(t, []string{"ssh.example.com", "web1"}, a.hosts.enrolls[0].GetPrincipals(), "exactly the --principal names")
}

func TestEnrollNoFQDN(t *testing.T) {
	a := newAgent(t)
	a.run.then("hostname -f", reply{out: "hostname: Name or service not known", err: errExit})
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	assert.Equal(t, []string{"web1", "10.0.0.5", "2001:db8::5"}, a.hosts.enrolls[0].GetPrincipals())
}

func TestEnrollSignsWithHostKey(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, os.Remove(a.root+HostKeyPath))
	require.ErrorContains(t, a.enroll(t, EnrollOptions{}), "read host key")
	assertUntouched(t, a)

	a = newAgent(t) // a private key that is not the one of the .pub file
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	other, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	b, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	writeTest(t, a.root+HostKeyPath, string(pem.EncodeToMemory(b)), 0o600)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	assert.Equal(t, []string{authorized(other.PublicKey())}, a.hosts.enrolls[0].GetHostKeys(), "the key sshd signs with")

	a = newAgent(t) // an ECDSA key at the ed25519 path
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	b, err = ssh.MarshalPrivateKey(ec, "")
	require.NoError(t, err)
	writeTest(t, a.root+HostKeyPath, string(pem.EncodeToMemory(b)), 0o600)
	require.ErrorContains(t, a.enroll(t, EnrollOptions{}), "not an ssh-ed25519 key")
	assertUntouched(t, a)
}

func TestEnrollIdempotent(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	a.hosts.targets = append(a.hosts.targets, authorized(newSigner(t).PublicKey()))
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	assert.Equal(t, 1, strings.Count(a.file(t, DefaultSSHDConfig), IncludeLine))
	assert.Equal(t, IncludeLine+"\n"+origConfig, a.file(t, DefaultSSHDConfig))
	assert.Equal(t, strings.Join(a.hosts.targets, "\n")+"\n", a.file(t, Dir+"/target_ca.pub"))
}

func TestEnrollServerURL(t *testing.T) {
	for server, ok := range map[string]bool{
		"http://example.com": false, "ftp://example.com": false, "https://": false, "not a url": false,
		"http://localhost:1": true, "https://127.0.0.1:1": true, "http://[::1]:1": true,
	} {
		a := newAgent(t)
		err := a.enroll(t, EnrollOptions{Server: server})
		if ok {
			assert.NotErrorIs(t, err, errServerScheme, server) // an unreachable server fails later
		} else {
			require.ErrorIs(t, err, errServerScheme, server)
			assert.EqualError(t, err, "--server must use https", server)
			assert.Empty(t, a.run.calls, server)
		}
	}
	a := newAgent(t) // the fake API runs on http://127.0.0.1:N
	require.NoError(t, a.enroll(t, EnrollOptions{}))
}

func TestEnrollTokenSource(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{Token: strings.NewReader("  wht_x\n")}))
	assert.Equal(t, "wht_x", a.hosts.enrolls[0].GetToken())

	for _, c := range []struct{ in, want string }{
		{"", "join token is empty"},
		{" \n\t", "join token is empty"},
		{strings.Repeat("a", 4097), "join token is too long"},
		{strings.Repeat("a", 1<<20), "join token is too long"},
	} {
		a := newAgent(t)
		assert.EqualError(t, a.enroll(t, EnrollOptions{Token: strings.NewReader(c.in)}), c.want)
		assert.Empty(t, a.hosts.enrolls)
		assert.Empty(t, a.run.calls)
	}
}

func TestEnrollAPIError(t *testing.T) {
	a := newAgent(t)
	a.hosts.err = connect.NewError(connect.CodePermissionDenied, errors.New("invalid join token"))
	err := a.enroll(t, EnrollOptions{Token: strings.NewReader("wht_secret_value")})
	require.ErrorContains(t, err, "invalid join token")
	if strings.Contains(err.Error(), "wht_secret_value") {
		t.Fatal("the error holds the join token")
	}
	assert.Equal(t, origConfig, a.file(t, DefaultSSHDConfig))
	assert.Empty(t, a.file(t, Dir+"/host.json"))
	assert.NoDirExists(t, a.root+Dir)
	assert.Equal(t, []string{sshdCheck, sshdDump, "hostname -f"}, a.run.calls)
}

func TestEnrollRefusesBadAnswer(t *testing.T) {
	a := newAgent(t)
	a.hosts.targets = []string{a.hosts.targets[0] + "\nTrustedUserCAKeys /tmp/x"}
	require.ErrorContains(t, a.enroll(t, EnrollOptions{}), "invalid target CA key", "a key with an extra line")
	assert.NoDirExists(t, a.root+Dir)
	assert.Equal(t, origConfig, a.file(t, DefaultSSHDConfig))

	a = newAgent(t)
	c, err := sshca.SignHost(a.hosts.ca, newSigner(t).PublicKey(), []string{"x"}, 1, time.Now())
	require.NoError(t, err)
	a.hosts.targets = []string{authorized(c)}
	require.ErrorContains(t, a.enroll(t, EnrollOptions{}), "invalid target CA key", "a certificate is no CA key")
	assert.NoDirExists(t, a.root+Dir)

	a = newAgent(t)
	a.hosts.certKey = newSigner(t).PublicKey()
	require.ErrorContains(t, a.enroll(t, EnrollOptions{}), "another key")
	assert.NoDirExists(t, a.root+Dir)
	assert.Equal(t, origConfig, a.file(t, DefaultSSHDConfig))
}

func TestRenew(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	a.run.calls = nil
	a.hosts.targets = append(a.hosts.targets, authorized(newSigner(t).PublicKey()))
	require.NoError(t, Renew(context.Background(), a.env))
	assert.Equal(t, 1, a.hosts.renews)
	assert.Equal(t, strings.Join(a.hosts.targets, "\n")+"\n", a.file(t, Dir+"/target_ca.pub"))
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub")))
	require.NoError(t, err)
	assert.Equal(t, []string{"web1"}, pub.(*ssh.Certificate).ValidPrincipals)
	assert.Equal(t, []string{sshdCheck, reloadSSHD}, a.run.calls)

	a = newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{NoRestart: true}))
	a.run.calls = nil
	require.NoError(t, Renew(context.Background(), a.env))
	assert.Equal(t, []string{sshdCheck}, a.run.calls)

	a.hosts.err = connect.NewError(connect.CodeFailedPrecondition, errors.New("host revoked"))
	cert, cfg := a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub"), a.file(t, DefaultSSHDConfig)
	a.run.calls = nil
	require.ErrorContains(t, Renew(context.Background(), a.env), "host revoked")
	assert.Equal(t, cert, a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub"))
	assert.Equal(t, cfg, a.file(t, DefaultSSHDConfig))
	assert.Empty(t, a.run.calls)
}

func TestRenewNotEnrolled(t *testing.T) {
	require.ErrorContains(t, Renew(context.Background(), newAgent(t).env), "host.json")
}

func TestRenewWithoutHostKey(t *testing.T) {
	a := newAgent(t)
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	cert, ca := a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub"), a.file(t, Dir+"/target_ca.pub")
	require.NoError(t, os.Remove(a.root+HostKeyPath))
	a.run.calls = nil
	require.ErrorContains(t, Renew(context.Background(), a.env), "read host key")
	assert.Nil(t, a.hosts.nonce, "no BeginRenew")
	assert.Equal(t, cert, a.file(t, Dir+"/ssh_host_ed25519_key-cert.pub"))
	assert.Equal(t, ca, a.file(t, Dir+"/target_ca.pub"))
	assert.Empty(t, a.run.calls)
}

func TestStatus(t *testing.T) {
	a := newAgent(t)
	require.ErrorContains(t, Status(a.env), "host.json")
	require.NoError(t, a.enroll(t, EnrollOptions{}))
	a.out.Reset()
	require.NoError(t, Status(a.env))
	assert.Contains(t, a.out.String(), a.hosts.hostID.String())
	assert.Contains(t, a.out.String(), "web1.example.com")
	assert.Contains(t, a.out.String(), "valid until")

	for age, want := range map[time.Duration]string{25 * 24 * time.Hour: "certificate expires in 1", 31 * 24 * time.Hour: "certificate expired at"} {
		c, err := sshca.SignHost(a.hosts.ca, a.hosts.hostKey, []string{"web1"}, 42, time.Now().Add(-age))
		require.NoError(t, err)
		writeTest(t, a.root+Dir+"/ssh_host_ed25519_key-cert.pub", authorized(c)+"\n", 0o644)
		require.ErrorContains(t, Status(a.env), want, age)
	}
	writeTest(t, a.root+Dir+"/ssh_host_ed25519_key-cert.pub", "garbage\n", 0o644)
	require.Error(t, Status(a.env))
}

func TestPrincipals(t *testing.T) {
	addrs := []net.Addr{ipNet("127.0.0.1"), ipNet("::1"), ipNet("fe80::1"), ipNet("169.254.1.1"), ipNet("10.0.0.5"),
		&net.IPAddr{IP: net.ParseIP("192.0.2.1")}, ipNet("10.0.0.5")}
	assert.Equal(t, []string{"web1.example.com", "web1", "10.0.0.5", "192.0.2.1"}, principals(nil, "web1.example.com", "web1", addrs))
	assert.Equal(t, []string{"a", "web1"}, principals([]string{"a", "", "web1", "a"}, "web1.example.com", "web1", addrs), "only --principal")
	assert.Equal(t, []string{"web1"}, principals(nil, "", "web1", nil))
	assert.Equal(t, []string{"web1"}, principals(nil, "localhost.localdomain", "web1", nil))
	assert.Equal(t, []string{"web1"}, principals(nil, "localhost", "web1", nil))
}
