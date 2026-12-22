// Package credential stores the secrets of resources: encrypted, write-only.
// Only Reveal returns plaintext, and only the gateway path calls it.
package credential

import (
	"crypto/tls"
	"fmt"
	"slices"

	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
)

const (
	maxPassword     = 1024
	maxPrivateKey   = 16384
	maxAPIKey       = 4096
	maxClientSecret = 1024
	// MaxClientCert bounds a PEM certificate and key in one value.
	MaxClientCert = 16384
)

// Slots of a resource: the session credential, the read-only credential of
// agents in databases and the credential Enterprise modules manage the
// resource with (the only slot with a login name, set by SetAdmin).
const (
	SlotPrimary       = "primary"
	SlotAgentReadonly = "agent_readonly"
	SlotAdmin         = "admin"
)

// Secret is a decrypted credential: a value, or a vault:// reference the
// gateway resolves per session (Value nil).
type Secret struct {
	Kind     connector.CredentialKind
	Value    []byte
	Ref      string
	Username string // the login name of the admin slot; "" elsewhere
	Version  int64  // credential.updated_at in microseconds
}

func invalid(msg string) error { return fmt.Errorf("%w: %s", apperr.ErrInvalidArgument, msg) }

// checkSlot refuses an unknown slot.
func checkSlot(slot string) error {
	if slot != SlotPrimary && slot != SlotAgentReadonly && slot != SlotAdmin {
		return invalid("unknown credential slot")
	}
	return nil
}

// checkUnnamedSlot refuses an unknown slot and the admin slot, which needs
// a login name (SetAdmin).
func checkUnnamedSlot(slot string) error {
	if slot == SlotAdmin {
		return errAdminUsername
	}
	return checkSlot(slot)
}

// checks holds the validation of each credential kind; the errors never echo the value.
var checks = map[connector.CredentialKind]func([]byte) error{
	connector.CredentialPassword: func(v []byte) error {
		if len(v) > maxPassword {
			return invalid("password is longer than 1024 bytes")
		}
		return nil
	},
	connector.CredentialPrivateKey: func(v []byte) error {
		if len(v) > maxPrivateKey {
			return invalid("private key is longer than 16384 bytes")
		}
		if _, err := ssh.ParseRawPrivateKey(v); err != nil {
			return invalid("private key is not a valid unencrypted key")
		}
		return nil
	},
	connector.CredentialClientCert: func(v []byte) error {
		if len(v) > MaxClientCert {
			return invalid("client certificate is longer than 16384 bytes")
		}
		if _, err := tls.X509KeyPair(v, v); err != nil {
			return invalid("client certificate is not a valid certificate and key")
		}
		return nil
	},
	connector.CredentialAPIKey: func(v []byte) error {
		if len(v) > maxAPIKey || slices.ContainsFunc(v, func(b byte) bool { return b < 0x21 || b > 0x7E }) {
			return invalid("api key must be 1 to 4096 printable characters without spaces")
		}
		return nil
	},
	connector.CredentialHeaders:    checkHeaders,
	connector.CredentialBasic:      checkBasic,
	connector.CredentialCookie:     checkCookie,
	connector.CredentialKubeconfig: checkKubeconfig,
	connector.CredentialOAuthClientSecret: func(v []byte) error {
		if len(v) > maxClientSecret || slices.ContainsFunc(v, func(b byte) bool { return b < 0x20 || b > 0x7E }) {
			return invalid("oauth client secret must be 1 to 1024 printable characters")
		}
		return nil
	},
}

// validate checks value against kind without ever echoing it. ssh_ca takes
// no value; every other kind needs one.
func validate(kind connector.CredentialKind, value []byte) error {
	if kind == connector.CredentialSSHCA {
		if len(value) != 0 {
			return invalid("ssh_ca takes no value")
		}
		return nil
	}
	if len(value) == 0 {
		return invalid("credential value is empty")
	}
	check, ok := checks[kind]
	if !ok {
		return invalid("unknown credential kind")
	}
	return check(value)
}
