package testca_test

import (
	"crypto/x509"
	"testing"

	"github.com/werbot/werbot/sdk/sdktest/testca"
)

// TestIssueVerifiesAgainstItsCAOnly: a leaf verifies for its usage and names
// against the PEM of its own CA and fails against another CA.
func TestIssueVerifiesAgainstItsCAOnly(t *testing.T) {
	ca := testca.New(t)
	pair, both := ca.Issue(t, x509.ExtKeyUsageServerAuth)
	if both == "" || len(pair.Certificate) == 0 {
		t.Fatal("Issue returned no certificate or no PEM")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	verify := func(caPEM, name string) error {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(caPEM)) {
			t.Fatal("CA PEM holds no certificate")
		}
		_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
		return err
	}
	for _, name := range []string{"localhost", "sink.werbot.test", "127.0.0.1", "::1"} {
		if err := verify(ca.PEM, name); err != nil {
			t.Errorf("verify %s against own CA: %v", name, err)
		}
	}
	if err := leaf.CheckSignatureFrom(ca.Cert); err != nil {
		t.Errorf("leaf is not signed by Cert: %v", err)
	}
	if err := verify(testca.New(t).PEM, "localhost"); err == nil {
		t.Error("leaf verifies against another CA")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: x509.NewCertPool(), DNSName: "localhost"}); err == nil {
		t.Error("leaf verifies without its CA")
	}
}
