package sshca

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestEnrollPayload(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("wht_x"))
	got := EnrollPayload("wht_x", "web-1.example", []string{"10.0.0.1", "web-1"}, key)
	want := append([]byte("werbot-host-enroll@werbot.com\x00"+hex.EncodeToString(sum[:])+"\x00web-1.example\x0010.0.0.1,web-1\x00"), key.Marshal()...)
	if !bytes.Equal(got, want) {
		t.Fatalf("EnrollPayload = %q, want %q", got, want)
	}
	if bytes.Contains(got, []byte("wht_x")) {
		t.Fatal("payload holds the join token")
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := ssh.NewPublicKey(other)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string][]byte{
		"token":      EnrollPayload("wht_y", "web-1.example", []string{"10.0.0.1", "web-1"}, key),
		"hostname":   EnrollPayload("wht_x", "web-2.example", []string{"10.0.0.1", "web-1"}, key),
		"principals": EnrollPayload("wht_x", "web-1.example", []string{"10.0.0.1"}, key),
		"key":        EnrollPayload("wht_x", "web-1.example", []string{"10.0.0.1", "web-1"}, otherKey),
		"renew":      RenewPayload([16]byte{}, nil),
	} {
		if bytes.Equal(got, p) {
			t.Fatalf("payload ignores the %s", name)
		}
	}
}
