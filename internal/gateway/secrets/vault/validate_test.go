package vault

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/secrets"
)

func validStore() secrets.Store {
	return secrets.Store{
		Kind: "vault", Address: "https://vault.example:8200", Namespace: "team-a",
		KVMounts: map[string]int{"secret": 2, "kv": 1}, AuthMethod: "jwt",
		AuthConfig: map[string]string{"role": "gw", "mount": "werbot-jwt", "audience": "vault"},
	}
}

func TestVaultDescribed(t *testing.T) {
	p, ok := secrets.LookupScheme("vault")
	require.True(t, ok)
	require.IsType(t, &Provider{}, p)
	d, ok := p.(secrets.Describer)
	require.True(t, ok)
	assert.Equal(t, "vault", d.Scheme())
	assert.Empty(t, d.Feature())
	assert.Contains(t, secrets.Kinds(), p)
}

func TestVaultAuthMethods(t *testing.T) {
	assert.Equal(t, map[string]secrets.Material{
		"jwt": secrets.MaterialJWT, "kubernetes": secrets.MaterialSAToken,
		"approle": secrets.MaterialSecret, "token": secrets.MaterialSecret,
	}, New().AuthMethods())
}

func TestVaultValidateStore(t *testing.T) {
	for _, st := range []secrets.Store{
		validStore(),
		{Address: "http://10.0.0.1", AuthMethod: "token"},
		{Address: "https://v.example", AuthMethod: "approle", AuthConfig: map[string]string{"role_id": "r"}},
		{Address: "https://v.example", AuthMethod: "kubernetes", AuthConfig: map[string]string{"role": "r"}, CAPEM: otherCA(t)},
	} {
		got, err := New().ValidateStore(st)
		require.NoError(t, err, st)
		assert.Equal(t, st, got, "a valid store comes back unchanged")
	}

	mounts := map[string]int{}
	for i := range 65 {
		mounts["m"+strings.Repeat("x", i)] = 2
	}
	const (
		address   = "address must be an http or https url without credentials, query or fragment, up to 2048 bytes"
		namespace = "namespace must be up to 256 bytes of segments ^[A-Za-z0-9._-]{1,64}$ split by /, none . or .."
		caPEM     = "ca_pem must hold PEM certificates, up to 65536 bytes"
		kv        = "kv_mounts maps a one-segment mount to version 1 or 2"
		unknownK  = "auth_config has a key the auth method does not use"
	)
	for name, tc := range map[string]struct {
		mutate func(*secrets.Store)
		want   string
	}{
		"address ftp":         {func(s *secrets.Store) { s.Address = "ftp://v" }, address},
		"address userinfo":    {func(s *secrets.Store) { s.Address = "https://u:p@v" }, address},
		"address query":       {func(s *secrets.Store) { s.Address = "https://v?x=1" }, address},
		"address empty query": {func(s *secrets.Store) { s.Address = "https://v?" }, address},
		"address fragment":    {func(s *secrets.Store) { s.Address = "https://v#f" }, address},
		"address empty":       {func(s *secrets.Store) { s.Address = "" }, address},
		"address no host":     {func(s *secrets.Store) { s.Address = "https://" }, address},
		"address relative":    {func(s *secrets.Store) { s.Address = "vault.example" }, address},
		"address long":        {func(s *secrets.Store) { s.Address = "https://v/" + strings.Repeat("a", 2040) }, address},
		"ca_pem junk":         {func(s *secrets.Store) { s.CAPEM = "junk" }, caPEM},
		"ca_pem long":         {func(s *secrets.Store) { s.CAPEM = strings.Repeat("a", 65537) }, caPEM},
		"kv mount nested":     {func(s *secrets.Store) { s.KVMounts = map[string]int{"a/b": 2} }, kv},
		"kv mount dotdot":     {func(s *secrets.Store) { s.KVMounts = map[string]int{"..": 2} }, kv},
		"kv version 3":        {func(s *secrets.Store) { s.KVMounts = map[string]int{"kv": 3} }, kv},
		"kv too many":         {func(s *secrets.Store) { s.KVMounts = mounts }, "kv_mounts holds more than 64 mounts"},
		"method unknown":      {func(s *secrets.Store) { s.AuthMethod = "ldap" }, "auth_method must be jwt, kubernetes, approle or token"},
		"jwt without role":    {func(s *secrets.Store) { s.AuthConfig = map[string]string{"audience": "a"} }, "auth_config role is required"},
		"unknown config key":  {func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "r", "foo": "x"} }, unknownK},
		"role_id on jwt":      {func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "r", "role_id": "x"} }, unknownK},
		"role control char":   {func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "r\n"} }, "auth_config role is invalid"},
		"role long":           {func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": strings.Repeat("r", 257)} }, "auth_config role is invalid"},
		"audience empty":      {func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "r", "audience": ""} }, "auth_config audience is invalid"},
		"config mount nested": {func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "r", "mount": "a/b"} }, "auth_config mount is invalid"},
		"config mount dot":    {func(s *secrets.Store) { s.AuthConfig = map[string]string{"role": "r", "mount": "."} }, "auth_config mount is invalid"},
		"config mount long": {func(s *secrets.Store) {
			s.AuthConfig = map[string]string{"role": "r", "mount": strings.Repeat("m", 129)}
		}, "auth_config mount is invalid"},
		"namespace leading slash":  {func(s *secrets.Store) { s.Namespace = "/a" }, namespace},
		"namespace empty segment":  {func(s *secrets.Store) { s.Namespace = "a//b" }, namespace},
		"namespace dotdot":         {func(s *secrets.Store) { s.Namespace = "a/../b" }, namespace},
		"namespace segment long":   {func(s *secrets.Store) { s.Namespace = strings.Repeat("n", 65) }, namespace},
		"namespace long":           {func(s *secrets.Store) { s.Namespace = strings.Repeat("n/", 128) + "n" }, namespace},
		"approle without role_id":  {func(s *secrets.Store) { s.AuthMethod, s.AuthConfig = "approle", nil }, "auth_config role_id is required"},
		"token with config":        {func(s *secrets.Store) { s.AuthMethod = "token" }, unknownK},
		"kubernetes with audience": {func(s *secrets.Store) { s.AuthMethod = "kubernetes" }, unknownK},
	} {
		st := validStore()
		tc.mutate(&st)
		got, err := New().ValidateStore(st)
		require.Error(t, err, name)
		assert.Equal(t, tc.want, err.Error(), name)
		assert.Zero(t, got, name)
	}
}

func TestVaultValidateRef(t *testing.T) {
	st := validStore()
	for _, ok := range []secrets.Ref{
		{Store: "main", Mount: "secret", Path: "p", Key: "k", Version: 2},
		{Store: "main", Mount: "kv", Path: "p", Key: "k"},
		{Store: "main", Mount: "auto", Path: "p", Key: "k", Version: 2},
	} {
		assert.NoError(t, New().ValidateRef(st, ok), ok)
	}
	err := New().ValidateRef(st, secrets.Ref{Store: "main", Mount: "kv", Path: "p", Key: "k", Version: 2})
	require.Error(t, err)
	assert.Equal(t, "version requires kv v2", err.Error())
}

// otherKind is a provider of another scheme, so a reference of it parses.
type otherKind struct{}

func init() { secrets.Register(otherKind{}) }

func (otherKind) Kind() string { return "other_sm" }

func (otherKind) Fetch(context.Context, secrets.Store, secrets.Ref, secrets.Auth) ([]byte, error) {
	return nil, secrets.ErrUnavailable
}

func (otherKind) Scheme() string                           { return "other" }
func (otherKind) Feature() sdk.Feature                     { return sdk.FeatureCloudSecrets }
func (otherKind) AuthMethods() map[string]secrets.Material { return nil }

func (otherKind) ValidateStore(s secrets.Store) (secrets.Store, error) { return s, nil }

func (otherKind) ValidateRef(secrets.Store, secrets.Ref) error { return nil }
