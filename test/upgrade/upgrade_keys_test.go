//go:build upgrade

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

const (
	bulkRows = 20_000
	// rescueMax bounds the wait for a job whose server was killed: River gives
	// it to another one after 10 minutes, and the state follows a look later.
	rescueMax = 16 * time.Minute
	// bulkText starts the plain text of every bulk row.
	bulkText = "bulk-secret-"
)

// keyStand is a stand for changes of the installation key: a few secrets that
// are used, and an organization with many pools.
type keyStand struct {
	st   *stand
	sd   *seed
	bulk string // id of the organization with many pools
	// cookie is alice's session, of signIn. Every server and release here takes
	// it: a row of the shared database, which needs no installation key and
	// ends after 7 days without use.
	cookie string
}

// signIn signs alice in. The server takes 10 logins of one email from one
// address in a minute, so works does not sign in: a fast host passes that.
func (x *keyStand) signIn(t *testing.T) {
	t.Helper()
	x.cookie = x.st.session(t, "werbot", "alice@example.com", alicePassword)
}

// TestUpgradeSealedSecretsKeys upgrades a v1.2 installation that has changed
// its installation key before, and has one value under a key it lost. The first
// server is killed in the middle of the move; the next one ends it. Then the
// installation key changes again, with a stop and in two steps with two
// servers, and at last the way back is taken: v1.2 on the upgraded database
// changes nothing, on the backup it works.
func TestUpgradeSealedSecretsKeys(t *testing.T) {
	prev := st.fromV12(t, t.TempDir())
	k1, k2, k3, k4, lost := secretKey, testKey(2), testKey(3), testKey(4), testKey(9)
	st.run(t, "up", "-d", "--wait", "postgres", "werbot")
	x := &keyStand{st: st, sd: st.seedBeta(t, prev)}
	x.changeKeys(t, k2, k1)
	st.run(t, "up", "-d", "--wait", "werbot")
	x.addFresh(t) // under k2, the seed is under k1
	x.addBulk(t, lost)
	x.works(t, "werbot") // positive control

	st.run(t, "stop", "werbot")
	dump := st.backup(t, "v12.dump")
	st.env["WERBOT_VERSION"] = candidate
	st.run(t, "run", "--rm", "--no-deps", "werbot", "migrate")
	db := st.sealedDB(t)
	before := db.must(t)
	stray := onlyUnreadable(t, before)

	st.run(t, "up", "-d", "werbot")
	x.killInTheMiddle(t, db)
	assert.Equal(t, contents(before), contents(db.must(t)), "every value is whole after the kill")
	st.run(t, "up", "-d", "--wait", "werbot")
	x.works(t, "werbot") // while the bulk rows are being moved; the values it uses may have moved before the kill
	require.NoError(t, Poll(rescueMax, func(ctx context.Context) error { return db.left(ctx, 1) }))
	assert.Equal(t, contents(before), contents(db.must(t)))
	assert.Equal(t, stray, onlyUnreadable(t, db.must(t)), "the value of the lost key is untouched")
	st.requireLogged(t, "werbot", "stored secrets cannot be opened and stay as they are", x.bulk, `"table":"gateway"`, `"count":1,`)
	assert.Empty(t, st.psql(t, "SELECT resealed_key_id FROM installation"), "something is left")

	// the lost key turns up: its value opens, everything else stays
	x.changeKeys(t, k2, k1, lost)
	st.run(t, "up", "-d", "--wait", "werbot")
	before[slices.Index(before, stray)].Plain = hash(fmt.Append(nil, bulkText, bulkRows/2))
	want := contents(before)
	assert.Equal(t, want, contents(st.sealedDB(t).waitResealed(t)))

	st.run(t, "stop", "werbot") // a change of the key with a stop
	x.changeKeys(t, k3, k2, k1, lost)
	st.run(t, "up", "-d", "--wait", "werbot")
	assert.Equal(t, want, contents(st.sealedDB(t).waitResealed(t)))
	x.signIn(t) // on purpose: the password still signs in after the upgrade and the new keys
	x.works(t, "werbot")

	assert.Equal(t, want, contents(x.inTwoSteps(t, k4, k3, k2, k1, lost)))

	x.needsPrevious(t, k4)
	assert.Equal(t, want, contents(st.sealedDB(t).must(t)), "the new key alone opens every secret of the organizations")
	x.changeKeys(t, k4, k3, k2, k1, lost)
	x.oldOnUpgraded(t, prev)

	st.run(t, "stop", "werbot", "gateway") // the way back
	st.restore(t, dump)
	x.changeKeys(t, k2, k1)
	st.run(t, "up", "-d", "--wait", "werbot", "gateway")
	x.signIn(t) // the session in use is newer than the backup
	x.works(t, "werbot")
	x.changeKeys(t, k2, k1) // looks at the last logs too
}

// changeKeys sets the installation keys for the next start. That makes new
// containers, so it looks for secrets in the logs of the old ones first.
func (x *keyStand) changeKeys(t *testing.T, current string, previous ...string) {
	t.Helper()
	x.st.requireNoSecretLogged(t, targetPassword, bulkText)
	x.st.setKeys(current, previous...)
}

// addFresh adds a resource whose password gets the current installation key.
func (x *keyStand) addFresh(t *testing.T) {
	t.Helper()
	x.signIn(t)
	alice := x.st.api(t, x.cookie)
	id := createResource(t, alice, "fresh", "ssh", x.sd.poolID, nil, &sshv1.Config{Host: "sshtarget", Port: 2222, Login: "werbot"}, targetPassword)
	bind(t, alice, userID(t, alice), id)
	require.NoError(t, x.st.issueCert(t, "werbot", x.cookie)) // creates the user CA
}

// addBulk adds an organization with bulkRows pools, by SQL as in addSecond.
// Their host keys have both installation keys in turn, that of one the key lost.
func (x *keyStand) addBulk(t *testing.T, lost string) {
	t.Helper()
	s := x.st
	s.psql(t, "WITH o AS (INSERT INTO organization (name) VALUES ('Bulk') RETURNING id) INSERT INTO org_setting (org_id) SELECT id FROM o")
	x.bulk = s.psql(t, "SELECT id FROM organization WHERE name = 'Bulk'")
	k1, k2 := boxOf(t, secretKey), s.box(t)
	names, sealed, ids := make([]string, bulkRows), make([][]byte, bulkRows), make([]string, bulkRows)
	for i := range bulkRows {
		box := []*secretbox.Box{k1, k2}[i%2]
		if i == bulkRows/2 {
			box = boxOf(t, lost)
		}
		var err error
		sealed[i], ids[i], err = box.Seal(fmt.Append(nil, bulkText, i))
		require.NoError(t, err)
		names[i] = fmt.Sprintf("bulk-%d", i)
	}
	_, err := s.pool(t).Exec(t.Context(), `INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id)
		SELECT $1::uuid, * FROM unnest($2::text[], $3::bytea[], $4::text[])`, x.bulk, names, sealed, ids)
	require.NoError(t, err)
}

// works uses the secrets of the first organization on service: the pool host
// keys, the user CA and two passwords.
func (x *keyStand) works(t *testing.T, service string) {
	t.Helper()
	res, err := x.st.apiOn(t, service, x.cookie).Gateways.ListGateways(t.Context(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	require.NoError(t, err, service)
	require.NotEmpty(t, res.Msg.GetGateways())
	for _, g := range res.Msg.GetGateways() {
		assert.NotEmpty(t, g.GetHostKey(), "%s: pool %s", service, g.GetName())
	}
	require.NoError(t, x.st.issueCert(t, service, x.cookie), service)
	for _, resource := range []string{"web", "fresh"} {
		x.st.sshIDOn(t, x.sd, "gateway", "alice+"+resource) // dial refuses another host key than the first one
	}
}

// killInTheMiddle kills the server when it has moved a part of the bulk rows.
// A lock on the key of their organization holds it in the transaction of a
// batch until then.
func (x *keyStand) killInTheMiddle(t *testing.T, db sealedDB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), startMax)
	defer cancel()
	moved := func() (n int) {
		require.NoError(t, db.db.QueryRow(ctx, "SELECT count(*) FROM gateway WHERE org_id = $1 AND host_key_key_id LIKE 'org:%'", x.bulk).Scan(&n))
		return n
	}
	for moved() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	tx, err := db.db.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // read only
	_, err = tx.Exec(ctx, "SELECT 1 FROM org_key WHERE org_id = $1 FOR UPDATE", x.bulk)
	require.NoError(t, err)
	require.NoError(t, Poll(startMax, func(ctx context.Context) error {
		var waits bool
		if err := db.db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%FOR KEY SHARE%')").Scan(&waits); err != nil {
			return err
		}
		if !waits {
			return errors.New("no batch waits for the key")
		}
		return nil
	}), "the server moved everything before the test could stop it: raise bulkRows")
	x.st.run(t, "kill", "-s", "KILL", "werbot")
	n := moved()
	t.Logf("killed after %d of %d rows", n, bulkRows)
	require.Positive(t, n)
	require.Less(t, n, bulkRows-1)
}

// inTwoSteps changes the installation key to next with two servers, in the two
// steps of docs/organization-data.md, and returns the values after it. Both
// servers use every secret after each start. In step 2 server2 is stopped
// while the other one wraps the data keys with next: it could take the job and
// find its own key in place. Then it starts with its settings of step 1. It
// remembers no data key, and fails if step 1 did not give it next.
func (x *keyStand) inTwoSteps(t *testing.T, next, current string, previous ...string) []sealedValue {
	t.Helper()
	s := x.st
	start := func(service string, args ...string) {
		s.run(t, append(append([]string{"up", "-d", "--no-deps", "--wait"}, args...), service)...)
		x.works(t, "werbot")
		x.works(t, "server2")
	}
	s.env["SERVER2_VERSION"] = candidate
	start("server2")

	x.changeKeys(t, current, append([]string{next}, previous...)...)
	start("werbot")
	start("server2")

	x.changeKeys(t, next, append([]string{current}, previous...)...)
	s.run(t, "stop", "server2")
	s.run(t, "up", "-d", "--no-deps", "--wait", "werbot")
	x.wrappedWith(t, next)
	start("server2", "--no-recreate") // still the settings of step 1
	start("server2")
	out := s.sealedDB(t).waitResealed(t) // server2 may have wrapped the keys back: it stays until its look says that nothing is left
	s.run(t, "stop", "server2")
	return out
}

// wrappedWith waits until every data key is wrapped with key.
func (x *keyStand) wrappedWith(t *testing.T, key string) {
	t.Helper()
	query := "SELECT count(*) FROM org_key WHERE wrap_key_id <> '" + boxOf(t, key).KeyID() + "'"
	require.NoError(t, Poll(resealMax, func(context.Context) error {
		if n := x.st.psql(t, query); n != "0" {
			return fmt.Errorf("%s data keys have another wrapping", n)
		}
		return nil
	}))
}

// needsPrevious starts a server without the previous keys: it must refuse,
// because the values of the installation still have them.
func (x *keyStand) needsPrevious(t *testing.T, current string) {
	t.Helper()
	x.st.run(t, "stop", "werbot")
	x.changeKeys(t, current)
	ctx, cancel := context.WithTimeout(t.Context(), startMax)
	defer cancel()
	err := x.st.compose(ctx, nil, nil, "run", "--rm", "--no-deps", "-T", "werbot")
	require.ErrorContains(t, err, "unknown key id")
	require.NoError(t, ctx.Err(), "the server ran until the test stopped it")
}

// oldOnUpgraded starts the old release on the upgraded database, which nobody
// should do. What it answers goes to the test log; it must change no secret.
func (x *keyStand) oldOnUpgraded(t *testing.T, prev string) {
	t.Helper()
	s := x.st
	db := s.sealedDB(t)
	before := db.must(t)
	since := time.Now().UTC().Format(time.RFC3339)
	s.env["WERBOT_VERSION"] = upgradeFrom
	s.run(t, "up", "-d", "--wait", "werbot") // a server that does not start would change nothing either
	cookie := s.session(t, "werbot", "alice@example.com", alicePassword)
	_, listed := s.api(t, cookie).Gateways.ListGateways(t.Context(), connect.NewRequest(&werbotv1.ListGatewaysRequest{}))
	var ran error
	for range 10 { // time for the gateway to connect again
		if _, ran = x.sd.exec(s.addr(t, "gateway", 2222), "alice+web", "id"); ran == nil {
			break
		}
		time.Sleep(3 * time.Second)
	}
	t.Logf("OBSERVED v%s on the upgraded database | run a command | %v", prev, ran)
	require.Error(t, ran)
	s.requireMovedUnreadable(t, "werbot", listed, s.issueCert(t, "werbot", cookie))
	s.observeLogs(t, "werbot", since)
	assert.Equal(t, before, db.must(t), "no stored secret changes")
}
