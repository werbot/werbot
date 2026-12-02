package credential

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/credential/dbq"
)

// Limits of a secret store (the API bounds them too).
const (
	maxAddress     = 2048
	maxNamespace   = 256
	maxCAPEM       = 65536
	maxKVMounts    = 64
	maxPools       = 64
	maxAuthSecret  = 4096
	maxConfigValue = 256
)

var (
	storeNameRe = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)
	// mountRe is the mount rule of refs (sdk/secrets): one path segment.
	mountRe     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	namespaceRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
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

// needsSecret reports a login method with a sealed auth secret.
func needsSecret(method string) bool { return method == "approle" || method == "token" }

// encoded is a validated input in column form.
type encoded struct {
	kvMounts, authConfig []byte
	ciphertext           []byte // the sealed AuthSecret; nil without one
	keyID                *string
}

// encode validates in (all but the name and the pools' organization) and
// seals its auth secret.
func (s *Service) encode(in SecretStoreInput) (encoded, error) {
	for _, check := range []func(SecretStoreInput) error{checkAddress, checkNamespace, checkCAPEM, checkKVMounts, checkAuthConfig, checkAuthSecret} {
		if err := check(in); err != nil {
			return encoded{}, err
		}
	}
	if len(in.PoolIDs) == 0 || len(in.PoolIDs) > maxPools {
		return encoded{}, invalid("pool_ids must hold 1 to 64 pools")
	}
	e := encoded{kvMounts: object(in.KVMounts), authConfig: object(in.AuthConfig)}
	if in.AuthSecret != "" {
		ct, keyID, err := s.box.Seal([]byte(in.AuthSecret))
		if err != nil {
			return encoded{}, fmt.Errorf("credential: seal: %w", err)
		}
		e.ciphertext, e.keyID = ct, &keyID
	}
	return e, nil
}

// object is m as a JSON object, {} for nil; string-keyed maps of strings and
// ints always marshal.
func object[V any](m map[string]V) []byte {
	if m == nil {
		return []byte("{}")
	}
	b, _ := json.Marshal(m)
	return b
}

// keepSecret puts the stored auth secret of cur into enc when in brings
// none: only for the same approle or token method, at the same address and
// ca_pem, so a secret never follows a new destination or meaning silently
// (Ruling G7). jwt and kubernetes hold none.
func keepSecret(cur dbq.LockSecretStoreRow, in SecretStoreInput, enc *encoded) error {
	switch {
	case !needsSecret(in.AuthMethod) || enc.ciphertext != nil:
		return nil
	case cur.AuthMethod != in.AuthMethod:
		return invalid("auth secret is required")
	case cur.Address != in.Address || cur.CaPem != in.CAPEM:
		return invalid("changing the address or ca_pem needs the auth secret again")
	}
	enc.ciphertext, enc.keyID = cur.AuthSecretCiphertext, cur.KeyID
	return nil
}

// checkPools refuses pools that are not all distinct pools of org.
func checkPools(ctx context.Context, st Store, org uuid.UUID, ids []uuid.UUID) error {
	n, err := st.CountOrgPools(ctx, dbq.CountOrgPoolsParams{OrgID: org, Ids: ids})
	if err != nil {
		return err
	}
	if n != int64(len(ids)) {
		return invalid("pool_ids must be distinct pools of the organization")
	}
	return nil
}

func checkAddress(in SecretStoreInput) error {
	u, err := url.Parse(in.Address)
	if err != nil || len(in.Address) > maxAddress || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || strings.ContainsAny(in.Address, "?#") {
		return invalid("address must be an http or https url without credentials, query or fragment, up to 2048 bytes")
	}
	return nil
}

// checkNamespace allows "" (no namespace) or segments split by "/".
func checkNamespace(in SecretStoreInput) error {
	if in.Namespace == "" {
		return nil
	}
	if len(in.Namespace) > maxNamespace {
		return invalid("namespace is longer than 256 bytes")
	}
	for seg := range strings.SplitSeq(in.Namespace, "/") {
		if !segment(namespaceRe, seg) {
			return invalid("namespace segments must match ^[A-Za-z0-9._-]{1,64}$ and not be . or ..")
		}
	}
	return nil
}

func checkCAPEM(in SecretStoreInput) error {
	if in.CAPEM != "" && (len(in.CAPEM) > maxCAPEM || !x509.NewCertPool().AppendCertsFromPEM([]byte(in.CAPEM))) {
		return invalid("ca_pem must hold PEM certificates, up to 65536 bytes")
	}
	return nil
}

func checkKVMounts(in SecretStoreInput) error {
	if len(in.KVMounts) > maxKVMounts {
		return invalid("kv_mounts holds more than 64 mounts")
	}
	for mount, version := range in.KVMounts {
		if !segment(mountRe, mount) || (version != 1 && version != 2) {
			return invalid("kv_mounts maps a one-segment mount to version 1 or 2")
		}
	}
	return nil
}

func checkAuthConfig(in SecretStoreInput) error {
	keys, ok := authKeys[in.AuthMethod]
	if !ok {
		return invalid("auth_method must be jwt, kubernetes, approle or token")
	}
	for k, v := range in.AuthConfig {
		if _, ok := keys[k]; !ok {
			return invalid("auth_config has a key the auth method does not use")
		}
		if !configValue(k, v) {
			return invalid("auth_config " + k + " is invalid")
		}
	}
	for k, required := range keys {
		if required && in.AuthConfig[k] == "" {
			return invalid("auth_config " + k + " is required")
		}
	}
	return nil
}

// configValue checks a known auth_config value: mount by the ref mount rule,
// the others 1 to 256 bytes of UTF-8 without control characters.
func configValue(k, v string) bool {
	if k == "mount" {
		return segment(mountRe, v)
	}
	return v != "" && len(v) <= maxConfigValue && utf8.ValidString(v) && !strings.ContainsFunc(v, unicode.IsControl)
}

func checkAuthSecret(in SecretStoreInput) error {
	switch {
	case len(in.AuthSecret) > maxAuthSecret:
		return invalid("auth secret is longer than 4096 bytes")
	case in.AuthSecret != "" && !needsSecret(in.AuthMethod):
		return invalid("only approle and token stores take an auth secret")
	}
	return nil
}

// segment matches s against re, refusing . and .. (re allows dots).
func segment(re *regexp.Regexp, s string) bool { return re.MatchString(s) && s != "." && s != ".." }
