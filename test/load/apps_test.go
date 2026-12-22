//go:build load

package load

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

var (
	appSessions = flag.Int("load.app-sessions", 1000, "Apps: http sessions (app logins) on one gateway instance")
	appRate     = flag.Int("load.app-rate", 2000, "Apps: requests a second in total (a multiple of 100)")
	appFor      = flag.Duration("load.app-duration", time.Minute, "Apps: length of each of the two measured runs")
)

const (
	appsDomain   = "apps.load.test"
	appsName     = "load-app" // the slug: load-app.apps.load.test
	appsPort     = 8443       // the https front of the gateways in their containers (test/targets/apps.yaml)
	appsReady    = time.Minute
	appsLoginers = 32 // concurrent logins while the sessions open
	appsP99      = 5 * time.Millisecond
)

// TestApps is the load of the https front (K1, 13 §3.6): one gateway instance
// holds -load.app-sessions http sessions (one app login each) and serves
// -load.app-rate requests a second for -load.app-duration, once straight to
// the upstream and once through the front. Added p99 ≤ 5 ms; RSS of the
// gateway ≤ 200 MB + 256 kB per session; no failed request.
//
// The sessions are idle during the direct run. After an idle time of
// httpsfront.CheckTTL the first request of a session waits for its check on
// the server, so each session sends that one before the measured run: its
// latency is a row of its own, without a budget.
//
// The stand needs test/targets/apps.yaml: main_test.go passes it to
// cluster.Up as Options.Files. Run: make load LOAD_TESTS=Apps (Linux, the
// owner's load host only).
func TestApps(t *testing.T) {
	needStand(t)
	n, rate := *appSessions, *appRate
	upstream := startApp(t)
	ca := setAppsDomain(t)
	id := addApp(t, "http://host.docker.internal:"+upstream.port)
	front := frontClient(t, ca, n)
	require.Eventually(t, func() bool { // the front routes the app once its snapshot and certificate arrive
		res, err := front.Get("https://" + appsName + "." + appsDomain + "/.werbot/login") //nolint:noctx // bounded by the client timeout
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusFound
	}, appsReady, time.Second, "the front does not route %s", appsName)

	base := RSS(t, st, "gw1")
	cookies := loginAll(t, front, id, n)
	require.NoError(t, runAll(cookies, front)) // the first request of each opens its gateway session
	afterOpen := RSS(t, st, "gw1")

	total := int(appFor.Seconds() * float64(rate))
	direct := runLoad(rate, total, n, func(int) error { return get(upstream.client, "http://"+upstream.addr+"/echo", "") })
	app := func(i int) error { return get(front, appURL("/echo"), cookies[i]) }
	first := runLoad(rate, n, n, app)
	via := runLoad(rate, total, n, app)
	afterLoad := RSS(t, st, "gw1")

	add := P99(via.lat) - P99(direct.lat)
	rss := max(afterOpen, afterLoad)
	t.Logf("p99 direct %v, through the front %v; RSS before %d, after open %d, after load %d", P99(direct.lat), P99(via.lat), base, afterOpen, afterLoad)
	Report(t, "Apps", "failed requests", "0", fmt.Sprintf("%d direct, %d after idle, %d through the front", direct.errs, first.errs, via.errs), direct.errs+first.errs+via.errs == 0)
	Report(t, "Apps", fmt.Sprintf("p99 of the first request after %v idle", *appFor), "reference", ms(P99(first.lat)), true)
	Report(t, "Apps", fmt.Sprintf("added p99 at %d req/s, %d sessions", rate, n), "<= "+ms(appsP99), ms(add), add <= appsP99)
	Report(t, "Apps", "gateway RSS", fmt.Sprintf("<= %d", GatewayBudget(int64(n))), fmt.Sprint(rss), rss <= GatewayBudget(int64(n)))
}

// get sends one GET with cookie (none when empty) and reads the whole answer.
func get(c *http.Client, url, cookie string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return errors.New("status " + res.Status)
	}
	return nil
}

// runAll sends the first request of every session, appsLoginers at a time.
func runAll(cookies []string, c *http.Client) error {
	var g errgroup.Group
	g.SetLimit(appsLoginers)
	for _, ck := range cookies {
		g.Go(func() error { return get(c, appURL("/echo"), ck) })
	}
	return g.Wait()
}

// loadRun is the latencies of the requests of one run and how many failed.
type loadRun struct {
	lat  []time.Duration
	errs int
}

// runLoad starts total requests, rate a second (in bursts every 10 ms, an
// open loop: a slow answer delays no other request), session i%n for the
// i-th, and waits for all of them.
func runLoad(rate, total, n int, req func(i int) error) loadRun {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out loadRun
	)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for next := 0; next < total; {
		<-tick.C
		for range min(max(rate/100, 1), total-next) {
			i := next % n
			next++
			wg.Go(func() {
				t0 := time.Now()
				err := req(i)
				l := time.Since(t0)
				mu.Lock()
				defer mu.Unlock()
				out.lat = append(out.lat, l)
				if err != nil {
					out.errs++
				}
			})
		}
	}
	wg.Wait()
	return out
}
