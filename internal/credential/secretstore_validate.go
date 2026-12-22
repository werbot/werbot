package credential

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/credential/dbq"
	"github.com/werbot/werbot/sdk/secrets"
)

// Limits of a secret store the kinds share (the API bounds them too); the
// kind's ValidateStore bounds the rest.
const (
	maxPools      = 64
	maxAuthSecret = 4096
)

// encoded is a validated input in column form.
type encoded struct {
	store                secrets.Store    // the input as the kind normalized it, defaults included
	material             secrets.Material // what the auth method logs in with
	kvMounts, authConfig []byte
	ciphertext           []byte // the sealed AuthSecret; nil without one
	keyID                *string
}

// encode validates in as a store of kind of orgID (all but the name and the
// pools' organization) by the kind's rules, under the grants g, and seals its
// auth secret. A text the kind refuses with reaches the client as it is.
func (s *Service) encode(ctx context.Context, orgID uuid.UUID, g grants, kind string, in SecretStoreInput) (encoded, error) {
	d, err := describe(kind)
	if err != nil {
		return encoded{}, err
	}
	if err := g.licensed(d); err != nil {
		return encoded{}, err
	}
	material, ok := d.AuthMethods()[in.AuthMethod]
	if !ok {
		return encoded{}, ErrUnknownAuthMethod
	}
	if err := checkShared(in, material); err != nil {
		return encoded{}, err
	}
	store, err := d.ValidateStore(secrets.Store{Kind: kind, Address: in.Address, Namespace: in.Namespace, CAPEM: in.CAPEM,
		KVMounts: in.KVMounts, AuthMethod: in.AuthMethod, AuthConfig: in.AuthConfig})
	if err != nil {
		return encoded{}, invalid(err.Error())
	}
	store.Kind, store.AuthMethod = kind, in.AuthMethod // only the checked kind and method are stored
	e := encoded{store: store, material: material, kvMounts: object(store.KVMounts), authConfig: object(store.AuthConfig)}
	if in.AuthSecret != "" {
		ct, keyID, err := s.seal(ctx, orgID, []byte(in.AuthSecret))
		if err != nil {
			return encoded{}, err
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

// keepSecret puts the stored auth secret of cur into enc when the input
// brings none for a method with a secret, and only when the settings the
// secret belongs to stay (sameSettings): a secret never follows a new
// destination or meaning silently.
func keepSecret(cur dbq.LockSecretStoreRow, enc *encoded) error {
	if enc.material != secrets.MaterialSecret || enc.ciphertext != nil {
		return nil
	}
	if cur.AuthSecretCiphertext == nil {
		return invalid("auth secret is required")
	}
	if err := sameSettings(cur, enc.store); err != nil {
		return err
	}
	enc.ciphertext, enc.keyID = cur.AuthSecretCiphertext, cur.KeyID
	return nil
}

// sameSettings compares the stored settings cur with store: vault keeps the
// P3 rule and texts (the same method at the same address and ca_pem, Ruling
// G7), other kinds also need the same auth_config (C18).
func sameSettings(cur dbq.LockSecretStoreRow, store secrets.Store) error {
	moved := cur.Address != store.Address || cur.CaPem != store.CAPEM
	if cur.Kind == vaultKind {
		switch {
		case cur.AuthMethod != store.AuthMethod:
			return invalid("auth secret is required")
		case moved:
			return invalid("changing the address or ca_pem needs the auth secret again")
		}
		return nil
	}
	cfg, err := decodeObject[string](cur.AuthConfig)
	if err != nil {
		return err
	}
	if moved || cur.AuthMethod != store.AuthMethod || !maps.Equal(cfg, store.AuthConfig) {
		return ErrSecretNeeded
	}
	return nil
}

// checkPools refuses pools that are not all distinct pools of org.
func checkPools(ctx context.Context, st *dbq.Queries, org uuid.UUID, ids []uuid.UUID) error {
	n, err := st.CountOrgPools(ctx, dbq.CountOrgPoolsParams{OrgID: org, Ids: ids})
	if err != nil {
		return err
	}
	if n != int64(len(ids)) {
		return invalid("pool_ids must be distinct pools of the organization")
	}
	return nil
}

// checkShared applies the rules every kind shares: the auth secret, the
// pools and the workload subject.
func checkShared(in SecretStoreInput, material secrets.Material) error {
	if err := checkAuthSecret(in, material); err != nil {
		return err
	}
	if len(in.PoolIDs) == 0 || len(in.PoolIDs) > maxPools {
		return invalid("pool_ids must hold 1 to 64 pools")
	}
	return checkSubject(in.AuthConfig)
}

func checkAuthSecret(in SecretStoreInput, material secrets.Material) error {
	switch {
	case len(in.AuthSecret) > maxAuthSecret:
		return invalid("auth secret is longer than 4096 bytes")
	case in.AuthSecret != "" && material != secrets.MaterialSecret:
		return invalid("the auth method takes no auth secret")
	}
	return nil
}

// checkSubject refuses auth_config keys that would name the subject of the
// gateway's workload identity: the server sets it (G10).
func checkSubject(cfg map[string]string) error {
	for _, k := range []string{"sub", "subject"} {
		if _, ok := cfg[k]; ok {
			return invalid("auth_config must not set the workload subject")
		}
	}
	return nil
}
