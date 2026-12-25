package app

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/config"
)

// Private keys, sealed or not, and signed responses of sign-ins and refusals are in no log, no
// audit event and no answer but that of OpenConsole.
func TestIdPSecretsNotLoggedSAML(t *testing.T) {
	a := startServerOnly(t)
	ctx := context.Background()
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	a.logged(t, logs)
	a.apps = werbotv1connect.NewAppServiceClient(a.web, a.url)
	gcp := startSP(t, gcpEntity)
	id := a.addConsoleOf(t, gcp)
	a.opsTeam(t)

	var answers []string // of everything but OpenConsole
	answer := func(m proto.Message) {
		b, err := protojson.Marshal(m)
		require.NoError(t, err)
		answers = append(answers, string(b))
	}
	info := a.idpInfo(t)
	answer(info)
	gcp.learn(t, info.GetMetadataUrl())
	hidden := []string{"PRIVATE KEY"}
	signedIn := func(got arrival) {
		var sig struct {
			Value  string `xml:"Assertion>Signature>SignatureValue"`
			Digest string `xml:"Assertion>Signature>SignedInfo>Reference>DigestValue"`
		}
		require.NoError(t, xml.Unmarshal([]byte(got.plain), &sig))
		require.True(t, sig.Value != "" && sig.Digest != "")
		hidden = append(hidden, got.samlResponse, url.QueryEscape(got.samlResponse),
			base64.RawURLEncoding.EncodeToString([]byte(got.plain)), sig.Value, sig.Digest)
	}
	signedIn(signInTo(t, a.apps, gcp, &werbotv1.OpenConsoleRequest{ResourceId: id.String()}))
	fromCloud := signInTo(t, a.apps, gcp, a.consolePage(t, gcp.redirected(t, a.web)))
	assert.Equal(t, gcp.request(), fromCloud.InResponseTo)
	assert.Equal(t, relayState, fromCloud.relayState)
	signedIn(fromCloud)

	next, err := a.apps.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{}))
	require.NoError(t, err)
	answer(next.Msg)
	hidden = append(hidden, a.storedKeys(t)...)
	promoted, err := a.apps.RotateSAMLKey(ctx, connect.NewRequest(&werbotv1.RotateSAMLKeyRequest{Promote: true, NextCertPem: next.Msg.GetNextCertPem()}))
	require.NoError(t, err)
	answer(promoted.Msg)
	answers = append(answers, do(t, a.web, http.MethodGet, info.GetMetadataUrl(), nil).Body)

	refused := func(code connect.Code) {
		_, err := a.apps.OpenConsole(ctx, connect.NewRequest(&werbotv1.OpenConsoleRequest{ResourceId: id.String()}))
		require.Equal(t, code, connect.CodeOf(err))
		answers = append(answers, err.Error())
	}
	_, err = a.sys.Exec(ctx, "UPDATE team SET name = E'o\\x01ps'")
	require.NoError(t, err)
	refused(connect.CodeFailedPrecondition) // a team name that SAML cannot carry
	// Three bytes less leave the base64 of the rest as it was.
	_, err = a.sys.Exec(ctx, "UPDATE saml_idp_key SET key_ciphertext = substr(key_ciphertext, 4)")
	require.NoError(t, err)
	refused(connect.CodeInternal) // a stored key that cannot be read

	var audit string
	require.NoError(t, a.sys.QueryRow(ctx, "SELECT string_agg(e::text, ' ') FROM audit_event e").Scan(&audit))
	for _, action := range []string{"idp.saml.assertion", "idp.saml_key.rotate"} {
		require.True(t, strings.Contains(audit, action), action)
	}
	log := logs.String()
	require.True(t, strings.Contains(log, "a console did not open"), "the log has the identity provider")
	require.True(t, strings.Contains(log, "rpc failed"), "and its failures")
	for name, text := range map[string]string{"log": log, "audit": audit, "answers": strings.Join(answers, " ")} {
		for i, h := range hidden {
			assert.False(t, strings.Contains(text, h), "the %s carries hidden value %d", name, i)
		}
	}
}

// storedKeys are the forms of the current and the next signing key, sealed and
// open, that no log, audit event or answer may carry.
func (a *appsStack) storedKeys(t *testing.T) (forms []string) {
	t.Helper()
	keys, err := orgkey.New(t.Context(), a.pool, testServeOpts(t, config.Config{SecretKey: []byte(strings.Repeat("\x01", 32))}, a.pool).Box)
	require.NoError(t, err)
	t.Cleanup(keys.Close)
	var sealed [2][]byte
	var keyID [2]string
	require.NoError(t, a.sys.QueryRow(context.Background(), `SELECT key_ciphertext, key_id, next_key_ciphertext, next_key_id FROM saml_idp_key`).
		Scan(&sealed[0], &keyID[0], &sealed[1], &keyID[1]))
	for i := range sealed {
		der, err := keys.Open(t.Context(), a.orgID(t), sealed[i], keyID[i])
		require.NoError(t, err)
		parsed, err := x509.ParsePKCS8PrivateKey(der)
		require.NoError(t, err)
		key, ok := parsed.(*rsa.PrivateKey)
		require.True(t, ok)
		forms = append(forms, key.D.String(), key.Primes[0].String(), hex.EncodeToString(key.Primes[0].Bytes()))
		for _, b := range [][]byte{sealed[i], der, x509.MarshalPKCS1PrivateKey(key)} {
			forms = append(forms, spellings(b)...)
		}
	}
	return forms
}

// spellings are the texts that b turns into: base64, hex, the numbers of a
// printed slice, and what the two log handlers write for the bytes themselves.
// Each is a piece from behind the middle, where a private key has nothing in
// common with its certificate.
func spellings(b []byte) []string {
	var text, json bytes.Buffer
	slog.New(slog.NewTextHandler(&text, nil)).Info(string(b))
	slog.New(slog.NewJSONHandler(&json, nil)).Info(string(b))
	forms := []string{base64.StdEncoding.EncodeToString(b), hex.EncodeToString(b), fmt.Sprintf("%d", b), text.String(), json.String()}
	for i, f := range forms {
		at := len(f) * 2 / 3
		forms[i] = f[at : at+64]
	}
	return forms
}
