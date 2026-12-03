package sshca

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"golang.org/x/crypto/ssh"
)

// enrollDomain separates the host enrollment payload from any other signed data.
const enrollDomain = "werbot-host-enroll@werbot.com"

// EnrollPayload is the data a host signs with its host key to enroll: the
// domain, the SHA-256 of the join token (never the token itself), the
// hostname and the comma-joined principals, NUL-separated, then the wire
// form of the host key. The signature proves possession of the host key and
// binds it to this request.
func EnrollPayload(token, hostname string, principals []string, hostKey ssh.PublicKey) []byte {
	sum := sha256.Sum256([]byte(token))
	head := enrollDomain + "\x00" + hex.EncodeToString(sum[:]) + "\x00" + hostname + "\x00" + strings.Join(principals, ",") + "\x00"
	return append([]byte(head), hostKey.Marshal()...)
}
