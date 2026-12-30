//go:build upgrade

package upgrade

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
)

// TestUpgradeSealedSecrets upgrades a v1.2 installation that has a stored
// secret of every kind to the candidate (docs/upgrading.md): the first start
// moves the secrets of both organizations to their own keys, each one works
// as before, and those of accounts and of the installation stay as they are.
// Then a v1.2 server that somebody forgot runs beside the candidate: it
// cannot use the moved secrets, changes none of them, and what it writes
// works and is moved later.
func TestUpgradeSealedSecrets(t *testing.T) {
	f := startFakes(t)
	prev := st.fromV12(t, f.dir)
	st.run(t, "up", "-d", "--wait", "postgres", "werbot", "fakes")
	x := st.seedSecrets(t, st.seedBeta(t, prev), f)
	x.use(t) // positive control: everything works before the upgrade
	cert := st.certSession(t, x.sd)
	st.run(t, "up", "-d", "--wait", "server2")
	for name, run := range x.oldServer(t) {
		require.NoError(t, run(), "the second v1.2 server before the upgrade: %s", name)
	}
	unmoved, columns := st.unmoved(t), st.ciphertextColumns(t)

	st.run(t, "stop", "server2", "werbot") // the standalone gateway keeps running
	st.env["WERBOT_VERSION"] = candidate
	st.run(t, "run", "--rm", "--no-deps", "werbot", "migrate")
	db := st.sealedDB(t)
	before := db.must(t)
	requireEveryKind(t, before, columns, x.second)
	for _, v := range before {
		require.Equal(t, db.keyID, v.KeyID, "%s: migrations move nothing", v.Column)
	}

	st.run(t, "up", "-d", "--wait", "werbot")
	started := time.Now()
	assert.Equal(t, contents(before), contents(db.waitResealed(t)))
	t.Logf("resealed_key_id set %s after the server was healthy, %d values", time.Since(started).Round(time.Second), len(before))
	for _, message := range []string{"moving stored secrets to the keys of their organizations", "secrets moved to the key of the organization",
		"stored secrets of all organizations are sealed with their own keys"} {
		st.requireLogged(t, "werbot", message)
	}
	st.sshID(t, x.sd) // the v1.2 gateway on the candidate server (N-1)
	st.sshID(t, cert) // a certificate from before the upgrade
	x.recordingVerifies(t)
	st.env["GATEWAY_VERSION"] = candidate
	st.run(t, "up", "-d", "gateway") // its new process logs in to the secret store again
	waitInstance(t, st.api(t, x.cookie), x.sd.poolID, "dev")
	x.use(t)
	x.renew(t)
	assert.Equal(t, unmoved, st.unmoved(t))

	x.beside(t, db, prev)
	assert.Equal(t, unmoved, st.unmoved(t))
	st.requireNoSecretLogged(t, x.plain()...)
}

// fromV12 gives the stand, for this test alone, the v1.2 release it upgrades
// from, the services of docker-compose.reseal.yaml with dir as STAND_DIR and
// the first installation key. It returns the version of the release.
func (s *stand) fromV12(t *testing.T, dir string) string {
	t.Helper()
	if !strings.HasPrefix(upgradeFrom, "v1.2.") {
		t.Skipf("UPGRADE_FROM %s is not a v1.2 release", upgradeFrom)
	}
	env, files := s.env, s.files
	s.env, s.files = map[string]string{"WERBOT_VERSION": upgradeFrom, "GATEWAY_VERSION": upgradeFrom, "STAND_DIR": dir}, []string{"docker-compose.reseal.yaml"}
	t.Cleanup(func() { s.env, s.files = env, files }) // after the teardown
	t.Cleanup(s.teardown(t))
	return strings.TrimPrefix(upgradeFrom, "v")
}

// ciphertextColumns are the names of the columns for stored secrets in the version of the database that runs now.
func (s *stand) ciphertextColumns(t *testing.T) []string {
	t.Helper()
	return strings.Fields(s.psql(t, `SELECT table_name || '.' || column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND column_name ~ '(^|_)ciphertext$'`))
}

// requireEveryKind checks the seed: the first organization has a value in every sealed column of the
// catalog that was in old, the columns before the upgrade, the second one some. v1.2
// cannot have written to a column that the migrations added.
func requireEveryKind(t *testing.T, vs []sealedValue, old []string, second string) {
	t.Helper()
	require.Subset(t, st.ciphertextColumns(t), old, "a renamed column would not be checked")
	columns := strings.Fields(st.psql(t, `SELECT DISTINCT c.table_name || '.' || c.column_name FROM information_schema.columns c
		JOIN pg_policies p ON p.schemaname = c.table_schema AND p.tablename = c.table_name AND p.policyname = 'org_isolation'
		WHERE c.table_schema = 'public' AND c.column_name ~ '(^|_)ciphertext$'`))
	columns = slices.DeleteFunc(columns, func(c string) bool { return !slices.Contains(old, c) })
	t.Logf("sealed columns of the release: %s", strings.Join(columns, " "))
	require.NotEmpty(t, columns)
	for _, c := range columns {
		assert.True(t, slices.ContainsFunc(vs, func(v sealedValue) bool { return v.Column == c && v.Org != second }), "the seed has no %s", c)
	}
	assert.GreaterOrEqual(t, len(slices.DeleteFunc(slices.Clone(vs), func(v sealedValue) bool { return v.Org != second })), 3, "second organization")
}

// Names of oldServer that beside asks for.
const (
	listGateways  = "list the gateways (pool host keys)"
	issueUserCert = "issue a user certificate (user CA)"
	testSink      = "test the audit sink (webhook secret)"
	signInAtIDP   = "sign in through the identity provider (client secret)"
)

// oldServer are things the service server2 does with a stored secret of the
// first organization: an error is what its user is told.
func (x *secrets) oldServer(t *testing.T) map[string]func() error {
	t.Helper()
	s := x.st
	cookie := s.session(t, "server2", "alice@example.com", alicePassword) // a password hash, no sealed value
	alice := s.apiOn(t, "server2", cookie)
	return map[string]func() error{
		listGateways: func() error {
			_, err := alice.Gateways.ListGateways(t.Context(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
			return err
		},
		issueUserCert: func() error {
			return s.issueCert(t, "server2", cookie)
		},
		testSink: func() error {
			res, err := alice.Sinks.Test(t.Context(), connect.NewRequest(&werbotv1.AuditSinkServiceTestRequest{Id: x.sink}))
			if err == nil && !res.Msg.GetDelivered() {
				err = fmt.Errorf("not delivered: %s", res.Msg.GetError())
			}
			return err
		},
		signInAtIDP: func() error {
			if cookie, page := s.signIn(t, x.f, "server2", x.idp); cookie == "" {
				return fmt.Errorf("no session, the browser ended at %s", page)
			}
			return nil
		},
		"run a command through its built-in gateway (password)": func() error {
			addr := s.addr(t, "server2", 2222)
			var err error
			for range 10 { // a gateway that started just now may not serve yet
				if _, err = x.localSD.exec(addr, "alice+inner", "id"); err == nil {
					return nil
				}
				time.Sleep(3 * time.Second)
			}
			return err
		},
	}
}

// issueCert has the user CA sign a new key on service, for a CLI login that the
// user of the session cookie approves: only a CLI token gets a certificate.
func (s *stand) issueCert(t *testing.T, service, cookie string) error {
	t.Helper()
	base := "http://" + s.addr(t, service, 8080)
	tok := deviceLogin(t, base, cookie) // no value of an organization
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewPublicKey(pub)
	require.NoError(t, err)
	req := connect.NewRequest(&werbotv1.IssueUserCertRequest{PublicKey: string(gossh.MarshalAuthorizedKey(key))})
	req.Header().Set("Authorization", "Bearer "+tok.AccessToken)
	_, err = werbotv1connect.NewCertServiceClient(http.DefaultClient, base).IssueUserCert(t.Context(), req)
	return err
}

// beside runs the v1.2 server server2 beside the candidate, on moved secrets.
// What it answers and logs goes to the test log as OBSERVED.
func (x *secrets) beside(t *testing.T, db sealedDB, prev string) {
	t.Helper()
	s := x.st
	before := db.must(t)
	since := time.Now().UTC().Format(time.RFC3339)
	s.run(t, "up", "-d", "--wait", "server2")
	waitInstance(t, s.api(t, x.cookie), x.local, prev)
	errs := map[string]error{}
	for name, run := range x.oldServer(t) {
		errs[name] = run()
		t.Logf("OBSERVED v%s on a moved secret | %s | %v", prev, name, errs[name])
		assert.Error(t, errs[name], name)
	}
	s.requireMovedUnreadable(t, "server2", errs[listGateways], errs[issueUserCert])
	assert.ErrorContains(t, errs[testSink], "not delivered: sink secret cannot be opened")
	assert.ErrorContains(t, errs[signInAtIDP], "404 /api/oidc/"+x.idp+"/start")
	x.bob(t, "server2") // the second factor has the installation key: the old server still opens it

	old := s.apiOn(t, "server2", x.cookie)
	late := createResource(t, old, "late", "ssh", x.sd.poolID, nil, &sshv1.Config{Host: "sshtarget", Port: 2222, Login: "werbot"}, targetPassword)
	bind(t, old, userID(t, old), late)
	s.sshIDOn(t, x.sd, "gateway", "alice+late") // the candidate opens a secret that the old server wrote
	time.Sleep(30 * time.Second)                // the jobs of the old server take their turns

	after := db.must(t)
	assert.Subset(t, after, before, "the old server changes no moved secret")
	written := slices.DeleteFunc(slices.Clone(after), func(v sealedValue) bool { return v.own() })
	require.Len(t, written, 1, "secrets with the installation key")
	assert.Equal(t, "credential.ciphertext", written[0].Column)
	assert.Equal(t, "0", s.psql(t, "SELECT count(*) FROM audit_sink WHERE NOT enabled OR last_error NOT IN ('', 'sink secret cannot be opened')"),
		"the old server disables no sink; either server may have made the last delivery")
	s.observeDB(t, "with the old server running")
	s.observeLogs(t, "server2", since)

	x.moveLate(t, db, after)
	x.renewCarol(t) // the old server ended no session
	x.delivered(t)  // also what the old server failed to deliver
	assert.Equal(t, "0", s.psql(t, "SELECT count(*) FROM audit_sink WHERE last_error <> '' OR failing_since IS NOT NULL"), "sinks recovered")
	s.sshIDOn(t, x.sd, "gateway", "alice+late")
}

// moveLate has the candidate move the secret of the old server. It looks for
// such secrets when it starts and then once an hour, so it is started again:
// first beside the old server, which may take the job and fail it, then alone.
func (x *secrets) moveLate(t *testing.T, db sealedDB, want []sealedValue) {
	t.Helper()
	s := x.st
	restart := func() {
		s.run(t, "restart", "werbot")
		s.run(t, "up", "-d", "--wait", "werbot")
	}
	restart()
	err := Poll(90*time.Second, func(ctx context.Context) error {
		vs, err := db.read(ctx)
		if err == nil && slices.ContainsFunc(vs, func(v sealedValue) bool { return !v.own() }) {
			err = errors.New("not moved")
		}
		return err
	})
	t.Logf("OBSERVED secret of the old server while it runs, 90 s after a restart of the candidate | %v (nil: moved)", err)
	s.observeDB(t, "after a restart of the candidate")
	s.run(t, "stop", "server2")
	if err != nil {
		restart()
	}
	assert.Equal(t, contents(want), contents(db.waitResealed(t)))
}
