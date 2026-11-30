package sshca

import (
	"bytes"
	"crypto/rand"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

func unix(t time.Time) uint64 { return uint64(t.Unix()) } //nolint:gosec // fixed 2026 test time

// checkSigned fails unless cert is ca's signature over pub, valid from now-1m to now+ttl.
func checkSigned(t *testing.T, cert *ssh.Certificate, ca ssh.Signer, pub ssh.PublicKey, ttl time.Duration) {
	t.Helper()
	if cert.ValidAfter != unix(testNow.Add(-time.Minute)) || cert.ValidBefore != unix(testNow.Add(ttl)) {
		t.Fatalf("window %d..%d", cert.ValidAfter, cert.ValidBefore)
	}
	if !bytes.Equal(cert.SignatureKey.Marshal(), ca.PublicKey().Marshal()) || !bytes.Equal(cert.Key.Marshal(), pub.Marshal()) {
		t.Fatal("certificate not signed by the CA for the key")
	}
}

func signTargetTest(t *testing.T, opts TargetOptions) *ssh.Certificate {
	t.Helper()
	cert, err := SignTarget(newSigner(t), newSigner(t).PublicKey(), "alice", "werbot:"+uuid.NewString(), 42, opts, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestSignTargetCert(t *testing.T) {
	ca := newSigner(t)
	pub := newSigner(t).PublicKey()
	keyID := "werbot:" + uuid.NewString()
	cert, err := SignTarget(ca, pub, "alice", keyID, 42, TargetOptions{}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if cert.CertType != ssh.UserCert || cert.KeyId != keyID || cert.Serial != 42 {
		t.Fatalf("CertType %d, KeyId %q, Serial %d", cert.CertType, cert.KeyId, cert.Serial)
	}
	if !slices.Equal(cert.ValidPrincipals, []string{"alice"}) {
		t.Fatalf("ValidPrincipals = %v", cert.ValidPrincipals)
	}
	checkSigned(t, cert, ca, pub, 5*time.Minute)
	if !maps.Equal(cert.Extensions, map[string]string{"permit-pty": ""}) {
		t.Fatalf("Extensions = %v", cert.Extensions)
	}
	if len(cert.CriticalOptions) != 0 {
		t.Fatalf("CriticalOptions = %v", cert.CriticalOptions)
	}
}

func TestTargetCertOnlyForLogin(t *testing.T) {
	cert := signTargetTest(t, TargetOptions{})
	checker := ssh.CertChecker{Clock: func() time.Time { return testNow }}
	if err := checker.CheckCert("alice", cert); err != nil {
		t.Fatalf("CheckCert: %v", err)
	}
	if err := checker.CheckCert("root", cert); err == nil {
		t.Fatal("certificate valid for a principal other than the login")
	}
	checker.Clock = func() time.Time { return testNow.Add(TargetCertTTL + time.Second) }
	if err := checker.CheckCert("alice", cert); err == nil {
		t.Fatal("certificate valid after its window")
	}
}

func TestSignTargetOptions(t *testing.T) {
	cert := signTargetTest(t, TargetOptions{PortForwarding: true})
	if !maps.Equal(cert.Extensions, map[string]string{"permit-pty": "", "permit-port-forwarding": ""}) {
		t.Fatalf("Extensions = %v", cert.Extensions)
	}
	if len(cert.CriticalOptions) != 0 {
		t.Fatalf("CriticalOptions = %v", cert.CriticalOptions)
	}
}

func TestSignTargetRejectsEmptyLogin(t *testing.T) {
	_, err := SignTarget(newSigner(t), newSigner(t).PublicKey(), "", "werbot:x", 1, TargetOptions{}, testNow)
	if err == nil || !strings.Contains(err.Error(), "sshca: empty login") {
		t.Fatalf("err = %v", err)
	}
}

func TestSignHostCert(t *testing.T) {
	ca := newSigner(t)
	pub := newSigner(t).PublicKey()
	principals := []string{"web-1", "web-1.example.com", "10.0.0.5"}
	cert, err := SignHost(ca, pub, principals, 7, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if cert.CertType != ssh.HostCert || cert.Serial != 7 || cert.KeyId != ssh.FingerprintSHA256(pub) {
		t.Fatalf("CertType %d, Serial %d, KeyId %q", cert.CertType, cert.Serial, cert.KeyId)
	}
	if !slices.Equal(cert.ValidPrincipals, principals) {
		t.Fatalf("ValidPrincipals = %v", cert.ValidPrincipals)
	}
	checkSigned(t, cert, ca, pub, 30*24*time.Hour)
	if len(cert.Extensions)+len(cert.CriticalOptions) != 0 {
		t.Fatalf("Extensions %v, CriticalOptions %v", cert.Extensions, cert.CriticalOptions)
	}
}

func TestHostCertOnlyForPrincipals(t *testing.T) {
	ca := newSigner(t)
	cert, err := SignHost(ca, newSigner(t).PublicKey(), []string{"web-1", "web-1.example.com"}, 7, testNow)
	if err != nil {
		t.Fatal(err)
	}
	checker := ssh.CertChecker{
		Clock:           func() time.Time { return testNow },
		IsHostAuthority: func(a ssh.PublicKey, _ string) bool { return bytes.Equal(a.Marshal(), ca.PublicKey().Marshal()) },
	}
	if err := checker.CheckHostKey("web-1.example.com:22", nil, cert); err != nil {
		t.Fatalf("CheckHostKey: %v", err)
	}
	if err := checker.CheckHostKey("web-2:22", nil, cert); err == nil {
		t.Fatal("host certificate valid for an address outside its principals")
	}
}

func TestSignHostRejectsEmptyPrincipals(t *testing.T) {
	for name, principals := range map[string][]string{"nil": nil, "empty": {}} {
		_, err := SignHost(newSigner(t), newSigner(t).PublicKey(), principals, 7, testNow)
		if err == nil || !strings.Contains(err.Error(), "sshca: empty principals") {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

// TestCryptoRejectsEmptyPrincipals guards the x/crypto version: v0.58.0 signed
// certificates without principals, v0.59.0 refuses them.
func TestCryptoRejectsEmptyPrincipals(t *testing.T) {
	ca := newSigner(t)
	for _, typ := range []uint32{ssh.UserCert, ssh.HostCert} {
		for name, principals := range map[string][]string{"none": nil, "empty entry": {""}} {
			cert := &ssh.Certificate{Key: newSigner(t).PublicKey(), CertType: typ, ValidPrincipals: principals, ValidBefore: ssh.CertTimeInfinity}
			if err := cert.SignCert(rand.Reader, ca); err == nil || !strings.Contains(err.Error(), "principal") {
				t.Fatalf("cert type %d, %s: SignCert err = %v", typ, name, err)
			}
		}
	}
}

func TestRenewPayload(t *testing.T) {
	host, nonce := uuid.New(), []byte{1, 2, 3}
	got := RenewPayload(host, nonce)
	want := append([]byte("werbot-host-renew@werbot.com\x00"+host.String()+"\x00"), nonce...)
	if !bytes.Equal(got, want) || !bytes.Equal(got, RenewPayload(host, nonce)) {
		t.Fatalf("RenewPayload = %q, want %q", got, want)
	}
	if bytes.Equal(got, RenewPayload(uuid.New(), nonce)) || bytes.Equal(got, RenewPayload(host, []byte{1, 2, 4})) {
		t.Fatal("payload ignores the host or the nonce")
	}
}

func TestOpenSSHReadsTargetCert(t *testing.T) {
	out := keygenList(t, signTargetTest(t, TargetOptions{}))
	for _, want := range []string{"user certificate", `ID: "werbot:`, "Principals: \n                alice", "permit-pty"} {
		if !strings.Contains(out, want) {
			t.Fatalf("ssh-keygen output lacks %q:\n%s", want, out)
		}
	}
}
