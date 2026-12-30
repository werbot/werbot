package app

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	auditdbq "github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/credential"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/identity/oidclogin"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// orgSecrets reads every stored secret of an organization the way the product
// does; each function returns the secret or what only it can make.
type orgSecrets map[string]func() (string, error)

func (o orgSecrets) read(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, get := range o {
		v, err := get()
		require.NoError(t, err, name)
		require.NotEmpty(t, v, name)
		out[name] = v
	}
	return out
}

// storeSecrets stores a secret of every kind for the organization of s.f
// through the services.
func storeSecrets(t *testing.T, s mcpStage) orgSecrets {
	t.Helper()
	ctx, org, d := t.Context(), s.f.OrgID, s.stage4.d
	owner := s.f.Principal(s.f.OwnerID)
	as := principal.With(ctx, owner)
	out := orgSecrets{}

	require.NoError(t, d.Credential.Set(ctx, org, s.f.ResourceID, credential.SlotPrimary, connector.CredentialPassword, []byte("password of "+org.String())))
	out["credential"] = func() (string, error) {
		sec, err := d.Credential.Reveal(ctx, org, s.f.ResourceID, credential.SlotPrimary)
		return string(sec.Value), err
	}
	store := s.storeOf(t, "vault-"+org.String()[24:], "approle", s.f.GatewayID)
	out["secret store"] = func() (string, error) { return d.Credential.StoreAuthSecret(ctx, org, s.f.GatewayID, store) }
	_, err := d.Credential.WorkloadCA(ctx, owner)
	require.NoError(t, err)
	mcp := s.mcpRes(t, "oauth")
	s.connectUser(t, s.f.MemberID, mcp)
	out["mcp token"] = func() (string, error) {
		tok, _, err := s.up.AccessToken(ctx, org, s.f.MemberID, mcp, false)
		return tok, err
	}

	_, err = d.Identity.UpdateSettings(as, owner, identity.OrgSettings{LLMBaseURL: "https://llm.example.test/v1", LLMModel: "m", LLMAPIKey: "llm " + org.String()},
		[]string{"llm_base_url", "llm_model", "llm_api_key"})
	require.NoError(t, err)
	out["llm"] = func() (string, error) {
		c, _, err := d.Identity.LLM(ctx, org)
		return c.APIKey, err
	}
	_, err = d.Identity.UserCA(ctx, org)
	require.NoError(t, err)
	_, err = d.Identity.StartRotation(as, owner, identity.CAPurposeUser, "")
	require.NoError(t, err)
	out["ca"] = func() (string, error) {
		ca, err := d.Identity.UserCA(ctx, org)
		if err != nil {
			return "", err
		}
		return string(ca.PublicKey().Marshal()), nil
	}

	idp, err := d.IdPs.Create(as, owner, oidclogin.IdP{Name: "idp", Issuer: "https://idp.example.test", ClientID: "c", ClientSecret: "client " + org.String(),
		Scopes: []string{"openid"}, Enabled: true})
	require.NoError(t, err)
	out["idp"] = func() (string, error) { i, err := d.IdPs.Get(ctx, idp.ID); return i.ClientSecret, err }
	require.NoError(t, dbx.InOrg(ctx, s.pool, org, s.f.MemberID, func(tx pgx.Tx) error {
		return d.IdPs.Link(ctx, tx, oidclogin.Link{IdPID: idp.ID, OrgID: org, UserID: s.f.MemberID, Subject: "s", Refresh: "refresh " + org.String()})
	}))
	out["idp link"] = func() (string, error) {
		links, err := d.IdPs.UserStaleLinks(ctx, org, s.f.MemberID, -time.Hour)
		if err != nil || len(links) != 1 {
			return "", errors.Join(err, fmt.Errorf("%d links", len(links)))
		}
		return links[0].Refresh, nil
	}

	_, err = d.Gateways.Create(as, "pool")
	require.NoError(t, err)
	_, err = s.sys.Exec(ctx, "DELETE FROM gateway WHERE org_id = $1 AND host_key_key_id = 'test' AND NOT EXISTS (SELECT 1 FROM resource WHERE gateway_id = gateway.id)", org)
	require.NoError(t, err) // the placeholders of the fixture
	_, err = s.sys.Exec(ctx, `UPDATE gateway g SET host_key_ciphertext = p.host_key_ciphertext, host_key_key_id = p.host_key_key_id FROM gateway p
		WHERE g.org_id = $1 AND p.org_id = $1 AND p.name = 'pool' AND g.host_key_key_id = 'test'`, org)
	require.NoError(t, err)
	out["gateway"] = func() (string, error) {
		pools, err := d.Gateways.PoolEndpoints(as, org)
		return pools[s.f.GatewayID].HostKey, err
	}

	sink, secret, err := d.Sinks.Create(as, owner, audit.Sink{Name: "siem", Kind: "webhook", Format: "native", Categories: []string{"audit"},
		Config: export.Config{URL: "https://siem.example.test/"}}, "")
	require.NoError(t, err)
	out["audit sink"] = func() (string, error) {
		var plain []byte
		err := dbx.InOrg(ctx, s.pool, org, uuid.Nil, func(tx pgx.Tx) error {
			row, err := auditdbq.New(tx).GetSinkForExport(ctx, auditdbq.GetSinkForExportParams{ID: sink.ID, OrgID: org})
			if err != nil {
				return err
			}
			plain, err = export.OpenSecret(ctx, d.Keys, org, row)
			return err
		})
		return string(plain), err
	}
	v, err := out["audit sink"]()
	require.NoError(t, err)
	require.Contains(t, v, secret)
	storeAppSecrets(t, s, out)
	return out
}

// sealedValue is one stored value of an organization.
type sealedValue struct{ column, ctid, key, plain string }

// movedColumns are the sealed columns that may hold a value of v1.2.0. The table
// org_storage came later and takes only keys of organizations.
func movedColumns(t *testing.T, tx pgx.Tx) []orglife.SealedColumn {
	t.Helper()
	cols, err := orglife.SealedColumns(t.Context(), tx)
	require.NoError(t, err)
	return slices.DeleteFunc(cols, func(c orglife.SealedColumn) bool { return c.Table == "org_storage" })
}

// sealedValues opens every sealed value of org that movedColumns names.
func sealedValues(t *testing.T, sys *pgxpool.Pool, keys *orgkey.Keys, org uuid.UUID) (out []sealedValue) {
	t.Helper()
	require.NoError(t, dbx.System(t.Context(), sys, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
		for _, c := range movedColumns(t, tx) {
			for _, name := range c.Ciphertexts {
				rows, err := tx.Query(t.Context(), fmt.Sprintf("SELECT ctid::text, %s, %s FROM %s WHERE org_id = $1 AND %[2]s IS NOT NULL", name, c.KeyID, c.Table), org)
				require.NoError(t, err)
				var ct []byte
				v := sealedValue{column: c.Table + "." + name}
				n := len(out)
				_, err = pgx.ForEachRow(rows, []any{&v.ctid, &ct, &v.key}, func() error {
					plain, err := keys.Open(t.Context(), org, ct, v.key)
					v.plain = string(plain)
					out = append(out, v)
					return err
				})
				require.NoError(t, err, "%s", v.column)
				require.Greater(t, len(out), n, "%s: the test stores no secret there", v.column)
			}
		}
		return nil
	}))
	return out
}

// asV12 seals every stored value of org with the installation key, as v1.2.0
// stored it, and drops the key of the organization.
func asV12(t *testing.T, sys *pgxpool.Pool, keys *orgkey.Keys, box *secretbox.Box, org uuid.UUID) {
	t.Helper()
	sealedValues(t, sys, keys, org) // every column has one
	require.NoError(t, dbx.System(t.Context(), sys, dbx.ReasonBootstrap, func(tx pgx.Tx) error {
		for _, c := range movedColumns(t, tx) {
			underInstallation(t, tx, c, keys, box, org)
		}
		_, err := tx.Exec(t.Context(), "DELETE FROM org_key WHERE org_id = $1", org)
		return err
	}))
	keys.ForgetAll()
}

// underInstallation seals the values of org in c with the installation key.
func underInstallation(t *testing.T, tx pgx.Tx, c orglife.SealedColumn, keys *orgkey.Keys, box *secretbox.Box, org uuid.UUID) {
	t.Helper()
	type row struct {
		ctid, key string
		cts       [][]byte
	}
	rows, err := tx.Query(t.Context(), fmt.Sprintf("SELECT ctid::text, %s, ARRAY[%s] FROM %s WHERE org_id = $1 AND %[1]s IS NOT NULL",
		c.KeyID, strings.Join(c.Ciphertexts, ", "), c.Table), org)
	require.NoError(t, err)
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x row, err error) { return x, r.Scan(&x.ctid, &x.key, &x.cts) })
	require.NoError(t, err)
	for _, r := range all {
		set, args := c.KeyID+" = $2", []any{r.ctid, box.KeyID()}
		for i, name := range c.Ciphertexts {
			if r.cts[i] == nil {
				continue
			}
			plain, err := keys.Open(t.Context(), org, r.cts[i], r.key)
			require.NoError(t, err)
			ct, _, err := box.Seal(plain)
			require.NoError(t, err)
			args = append(args, ct)
			set += fmt.Sprintf(", %s = $%d", name, len(args))
		}
		_, err := tx.Exec(t.Context(), fmt.Sprintf("UPDATE %s SET %s WHERE ctid = $1::text::tid", c.Table, set), args...)
		require.NoError(t, err)
	}
}

func keyIDs(vs []sealedValue) []string {
	ids := map[string]bool{}
	for _, v := range vs {
		ids[v.key] = true
	}
	return slices.Sorted(maps.Keys(ids))
}

func plains(vs []sealedValue) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.column + "=" + v.plain
	}
	slices.Sort(out)
	return out
}
