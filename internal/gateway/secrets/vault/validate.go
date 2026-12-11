package vault

import (
	"crypto/x509"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

// Limits of a vault store (the API bounds them too).
const (
	maxAddress     = 2048
	maxCAPEM       = 65536
	maxKVMounts    = 64
	maxConfigValue = 256
)

// authKeys lists the auth_config keys of each login method; true marks a
// required one. mount and audience default at login (jwt, kubernetes,
// approle; audience vault).
var authKeys = map[string]map[string]bool{
	"jwt":        {"role": true, "mount": false, "audience": false},
	"kubernetes": {"role": true, "mount": false},
	"approle":    {"role_id": true, "mount": false},
	"token":      {},
}

// Scheme is the reference scheme of vault stores.
func (*Provider) Scheme() string { return "vault" }

// Feature is "": vault stores are a core feature.
func (*Provider) Feature() sdk.Feature { return "" }

// AuthMethods maps each login method to the material it needs.
func (*Provider) AuthMethods() map[string]secrets.Material {
	return map[string]secrets.Material{
		"jwt": secrets.MaterialJWT, "kubernetes": secrets.MaterialSAToken,
		"approle": secrets.MaterialSecret, "token": secrets.MaterialSecret,
	}
}

// ValidateStore checks the address, namespace, ca_pem, kv_mounts and the
// auth_config of the login method; a valid store comes back unchanged.
func (*Provider) ValidateStore(store secrets.Store) (secrets.Store, error) {
	for _, check := range []func(secrets.Store) error{checkAddress, checkNamespace, checkCAPEM, checkKVMounts, checkAuthConfig} {
		if err := check(store); err != nil {
			return secrets.Store{}, err
		}
	}
	return store, nil
}

// ValidateRef refuses a version of a mount that kv_mounts lists as KV v1.
func (*Provider) ValidateRef(store secrets.Store, ref secrets.Ref) error {
	if ref.Version > 0 && store.KVMounts[ref.Mount] == 1 {
		return errors.New("version requires kv v2")
	}
	return nil
}

func checkAddress(s secrets.Store) error {
	if !secrets.ValidAddress(s.Address) || len(s.Address) > maxAddress || strings.ContainsAny(s.Address, "?#") {
		return errors.New("address must be an http or https url without credentials, query or fragment, up to 2048 bytes")
	}
	return nil
}

// checkNamespace allows "" (no namespace) or segments split by "/".
func checkNamespace(s secrets.Store) error {
	if !secrets.ValidNamespace(s.Namespace) {
		return errors.New("namespace must be up to 256 bytes of segments ^[A-Za-z0-9._-]{1,64}$ split by /, none . or ..") //nolint:revive,staticcheck // the P3 API text, kept verbatim
	}
	return nil
}

func checkCAPEM(s secrets.Store) error {
	if s.CAPEM != "" && (len(s.CAPEM) > maxCAPEM || !x509.NewCertPool().AppendCertsFromPEM([]byte(s.CAPEM))) {
		return errors.New("ca_pem must hold PEM certificates, up to 65536 bytes")
	}
	return nil
}

func checkKVMounts(s secrets.Store) error {
	if len(s.KVMounts) > maxKVMounts {
		return errors.New("kv_mounts holds more than 64 mounts")
	}
	for mount, version := range s.KVMounts {
		if !secrets.ValidMount(mount) || (version != 1 && version != 2) {
			return errors.New("kv_mounts maps a one-segment mount to version 1 or 2")
		}
	}
	return nil
}

func checkAuthConfig(s secrets.Store) error {
	keys, ok := authKeys[s.AuthMethod]
	if !ok {
		return errors.New("auth_method must be jwt, kubernetes, approle or token")
	}
	for k, v := range s.AuthConfig {
		if _, ok := keys[k]; !ok {
			return errors.New("auth_config has a key the auth method does not use")
		}
		if !configValue(k, v) {
			return errors.New("auth_config " + k + " is invalid")
		}
	}
	for k, required := range keys {
		if required && s.AuthConfig[k] == "" {
			return errors.New("auth_config " + k + " is required")
		}
	}
	return nil
}

// configValue checks a known auth_config value: mount by the ref mount rule,
// the others 1 to 256 bytes of UTF-8 without control characters.
func configValue(k, v string) bool {
	if k == "mount" {
		return secrets.ValidMount(v)
	}
	return v != "" && len(v) <= maxConfigValue && utf8.ValidString(v) && !strings.ContainsFunc(v, unicode.IsControl)
}
