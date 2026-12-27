package app

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/logging"
)

const (
	otherPublicURL = "http://copy.example.test"

	notConfirmed = "installation is not confirmed: sessions, mail, background jobs and deletions are stopped"
	nextStops    = "this is not the confirmed installation any more: the next start of the server will stop"
)

// markedServer is `werbot-server server` with its log and its metrics.
type markedServer struct {
	replica
	log     *syncBuffer
	metrics string
}

// startMarked runs a server on dbURL under publicURL, which names no port that it
// listens on, trusting testLicenseKey.
func startMarked(t *testing.T, dbURL, publicURL string, vars map[string]string) markedServer {
	t.Helper()
	s := markedServer{log: &syncBuffer{}, metrics: freeAddr(t)}
	all := markedEnv(t, dbURL, publicURL)
	all["WERBOT_METRICS_ADDR"] = s.metrics
	maps.Copy(all, vars)
	s.replica = startRunLogged(t, []string{"server"}, env(all), Options{LicenseKeys: testLicenseKeys}, s.log).healthy(t)
	return s
}

func markedEnv(t *testing.T, dbURL, publicURL string) map[string]string {
	t.Helper()
	return map[string]string{
		"WERBOT_DATABASE_URL": dbURL, "WERBOT_HTTP_ADDR": freeAddr(t), "WERBOT_PUBLIC_URL": publicURL,
		"WERBOT_SECRET_KEY": testSecretKey, "WERBOT_GATEWAY_ADDR": freeAddr(t), "WERBOT_DATA_DIR": t.TempDir(),
		"WERBOT_ENV": "development", "WERBOT_LOG_FORMAT": "json",
	}
}

// said are the lines of a JSON log whose message begins with msg.
func said(t *testing.T, log, msg string) (lines []map[string]any) {
	t.Helper()
	for line := range strings.Lines(log) {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m), line)
		if s, _ := m["msg"].(string); strings.HasPrefix(s, msg) {
			lines = append(lines, m)
		}
	}
	return lines
}

// stopped are the values of werbot_outbound_stopped and werbot_outbound_stopped_seconds.
func (s markedServer) stopped(t *testing.T) (stopped, seconds int) {
	t.Helper()
	res, err := http.Get("http://" + s.metrics + "/metrics")
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	values := map[string]int{}
	for line := range strings.Lines(string(b)) {
		if name, v, ok := strings.Cut(strings.TrimSpace(line), " "); ok && strings.HasPrefix(name, "werbot_outbound_stopped") {
			values[name], err = strconv.Atoi(v)
			require.NoError(t, err)
		}
	}
	require.Len(t, values, 2)
	return values["werbot_outbound_stopped"], values["werbot_outbound_stopped_seconds"]
}

func (s markedServer) requireActs(t *testing.T) {
	t.Helper()
	stopped, seconds := s.stopped(t)
	require.Equal(t, [2]int{0, 0}, [2]int{stopped, seconds}, s.log.String())
}

func (s markedServer) requireStopped(t *testing.T) (seconds int) {
	t.Helper()
	stopped, seconds := s.stopped(t)
	require.Equal(t, 1, stopped, s.log.String())
	return seconds
}

func recordedMarks(t *testing.T, sys *pgxpool.Pool) (bound, stopped string) {
	t.Helper()
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT coalesce(bound_to::text, ''), coalesce(stopped::text, '') FROM installation").Scan(&bound, &stopped))
	return bound, stopped
}

// markSetUp is what Setup leaves: from then on another database or address holds a server.
func markSetUp(t *testing.T, sys *pgxpool.Pool) {
	t.Helper()
	_, err := sys.Exec(t.Context(), "UPDATE installation SET setup_at = now()")
	require.NoError(t, err)
}

// confirmFor records the database of sys and address as those of the installation, which is
// set up.
func confirmFor(t *testing.T, sys *pgxpool.Pool, address string) {
	t.Helper()
	markSetUp(t, sys)
	_, err := sys.Exec(t.Context(), `UPDATE installation SET stopped = NULL, bound_to = jsonb_build_object('address', $1::text,
		'table', 'installation'::regclass::oid::bigint, 'database', (SELECT oid::bigint FROM pg_database WHERE datname = current_database()))`, address)
	require.NoError(t, err)
}

// TestAddressIdentity: which changes of WERBOT_PUBLIC_URL are another address.
func TestAddressIdentity(t *testing.T) {
	const name = "werbot.example.test"
	for url, want := range map[string]string{
		"https://" + name:             name,
		"http://" + name:              name,
		"https://WERBOT.Example.test": name,
		"HTTPS://" + name:             name,
		"https://" + name + ":443":    name,
		"http://" + name + ":80":      name,
		"https://" + name + "/":       name,
		"https://" + name + "/werbot": name,
		"https://other.example.test":  "other.example.test",
		"https://" + name + ":8443":   name + ":8443",
		"http://" + name + ":8443":    name + ":8443",
		"https://" + name + ":80":     name + ":80",
		"http://" + name + ":443":     name + ":443",
		"https://192.0.2.7":           "192.0.2.7",
		"https://[2001:DB8::7]:8443":  "[2001:db8::7]:8443",
	} {
		assert.Equal(t, want, addressOf(url), url)
	}
}

// TestHoldReasonLogged: the log says at the start why the server is held, since when,
// and with which command an operator confirms the installation.
func TestHoldReasonLogged(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	off := map[string]string{"WERBOT_OUTBOUND": "off"}
	reason := func(public string, vars map[string]string, msg string) map[string]any {
		t.Helper()
		s := startMarked(t, dbURL, public, vars)
		s.requireStopped(t)
		s.stop()
		lines := said(t, s.log.String(), msg)
		require.Len(t, lines, 1, s.log.String())
		assert.Equal(t, "WARN", lines[0]["level"])
		assert.NotEmpty(t, lines[0]["stopped_since"])
		assert.EqualValues(t, 0, lines[0]["gateways_expired"])
		assert.NotContains(t, lines[0], "gateways_until", "there is no gateway")
		return lines[0]
	}
	const isOff = "WERBOT_OUTBOUND is off: "

	line := reason(testPublicURL, off, isOff)
	assert.Equal(t, "switched_off", line["reason"])
	assert.Equal(t, confirmCommand, line["confirm"], "without the variable it is not confirmed yet")
	assert.Contains(t, line["msg"], "until the installation is confirmed and the server starts without it")

	line = reason(testPublicURL, nil, notConfirmed)
	assert.Equal(t, "never_confirmed", line["reason"])
	assert.Equal(t, confirmCommand, line["confirm"])
	assert.NotContains(t, line, "changed")

	confirmFor(t, sys, "localhost:8080")
	line = reason(testPublicURL, off, isOff)
	assert.Equal(t, "switched_off", line["reason"])
	assert.NotContains(t, line, "confirm", "removing the variable is enough")

	fx := dbtest.Org(t, pool)
	dbtest.Instance(t, pool, fx, dbtest.Gateway(t, pool, fx, "edge"))
	s := startMarked(t, dbURL, otherPublicURL, nil)
	lines := said(t, s.log.String(), notConfirmed)
	require.Len(t, lines, 1)
	assert.Equal(t, "changed", lines[0]["reason"])
	assert.Equal(t, "address", lines[0]["changed"])
	assert.Equal(t, "localhost:8080", lines[0]["recorded_address"])
	assert.Equal(t, "copy.example.test", lines[0]["address"])
	assert.Equal(t, confirmCommand, lines[0]["confirm"])
	assert.NotEmpty(t, lines[0]["gateways_until"])
}

// TestStoppedSinceSurvivesRestart: the age of a stop goes on over a restart, begins anew
// for another copy, and ends when the installation is confirmed.
func TestStoppedSinceSurvivesRestart(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	confirmFor(t, sys, "localhost:8080")
	s := startMarked(t, dbURL, otherPublicURL, nil)
	assert.Less(t, s.requireStopped(t), 60)
	s.stop()
	_, err := sys.Exec(t.Context(), "UPDATE installation SET stopped = jsonb_set(stopped, '{since}', to_jsonb(now() - interval '2 hours'))")
	require.NoError(t, err)

	s = startMarked(t, dbURL, otherPublicURL, nil)
	assert.InDelta(t, 7200, s.requireStopped(t), 60)
	s.stop()

	again := startMarked(t, dbURL, "http://third.example.test", nil)
	assert.Less(t, again.requireStopped(t), 60)
	again.stop()

	confirmFor(t, sys, "third.example.test")
	acts := startMarked(t, dbURL, "http://third.example.test", nil)
	acts.requireActs(t)
	_, stopped := recordedMarks(t, sys)
	assert.Empty(t, stopped)
}

// TestConfirmedWhileHeld: a held server sees within 10 s that the installation is
// confirmed and works on without a restart; with WERBOT_OUTBOUND=off it stays held.
func TestConfirmedWhileHeld(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	confirmFor(t, sys, "localhost:8080")
	s := startMarked(t, dbURL, otherPublicURL, nil)
	off := startMarked(t, dbURL, otherPublicURL, map[string]string{"WERBOT_OUTBOUND": "off"})
	s.requireStopped(t)
	require.False(t, riverRan(t, pool))

	confirmFor(t, sys, "copy.example.test")
	require.Eventually(t, func() bool { stopped, _ := s.stopped(t); return stopped == 0 }, heldPoll+3*time.Second, 100*time.Millisecond)
	s.requireActs(t)
	assert.True(t, riverRan(t, pool))
	assert.Len(t, said(t, s.log.String(), "installation confirmed"), 1)
	time.Sleep(time.Second)
	off.requireStopped(t)
}

// TestInstallationReminder: a server that acts goes on after a change of the marks and
// says that the next start will stop; a held one repeats its reason.
func TestInstallationReminder(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	markSetUp(t, sys)
	decided := func(publicURL string) (*installation, *hold, *syncBuffer) {
		t.Helper()
		var log syncBuffer
		i := newInstallation(config.Config{PublicURL: publicURL}, pool, logging.New(&log, "info", "json"))
		require.Equal(t, time.Hour, i.every)
		i.every = 20 * time.Millisecond
		h, err := i.hold(t.Context())
		require.NoError(t, err)
		return i, h, &log
	}
	acting, h, log := decided(testPublicURL)
	require.Nil(t, h)
	stop := acting.remind(t.Context())
	time.Sleep(200 * time.Millisecond)
	assert.Empty(t, said(t, log.String(), nextStops), "nothing has changed")

	_, err := sys.Exec(t.Context(), `UPDATE installation SET bound_to = bound_to || '{"cluster": "1"}'`)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(said(t, log.String(), nextStops)) > 1 }, 5*time.Second, 20*time.Millisecond)
	line := said(t, log.String(), nextStops)[0]
	assert.Equal(t, "WARN", line["level"])
	assert.Equal(t, "cluster", line["changed"])
	assert.Equal(t, confirmCommand, line["confirm"])
	stop()
	assert.Empty(t, said(t, log.String(), "installation is not confirmed"))
	_, stopped := recordedMarks(t, sys)
	assert.Empty(t, stopped, "it goes on")

	held, h, log := decided(testPublicURL)
	require.True(t, h.held())
	stop = held.remind(t.Context())
	defer stop()
	require.Eventually(t, func() bool { return len(said(t, log.String(), notConfirmed)) > 2 }, 5*time.Second, 20*time.Millisecond)
}

// A held server that can read the cluster number no more is not confirmed by that.
func TestClusterUnreadableConfirmsNothing(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	markSetUp(t, sys)
	i := newInstallation(config.Config{PublicURL: testPublicURL}, pool, slog.New(slog.DiscardHandler))
	_, err := i.hold(t.Context())
	require.NoError(t, err)
	_, err = sys.Exec(t.Context(), `UPDATE installation SET bound_to = bound_to || '{"cluster": "1"}'`)
	require.NoError(t, err)
	h, err := i.hold(t.Context())
	require.NoError(t, err)
	require.True(t, h.held())
	assert.False(t, i.confirmed(t.Context(), false))

	dbtest.ExecIn(t, pool.Config().ConnConfig.Database, "REVOKE EXECUTE ON FUNCTION pg_control_system() FROM PUBLIC")
	assert.False(t, i.confirmed(t.Context(), false))
	assert.True(t, i.confirmed(t.Context(), true), "control: the start could not read it either")
}
