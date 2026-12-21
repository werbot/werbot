//go:build install

package install

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"testing"
)

// TestMain brings the stand up for the tests and removes it, the machines with it, also on Ctrl-C. After a
// failed run it stays, so that make e2e-install can take its logs first. With -short no stand starts: the
// tests skip and only the code is vetted.
func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		os.Exit(m.Run())
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	_ = os.Remove(machinesLog)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if st, err = up(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "install stand: %v\n", err)
		if st != nil {
			_ = st.down()
		}
		return 1
	}
	done := make(chan struct{})
	defer close(done) // the end of the run is no signal: a failed run keeps its stand
	go func() {
		select {
		case <-ctx.Done():
			_ = st.down()
			os.Exit(130)
		case <-done:
		}
	}()
	code := m.Run()
	if binDir != "" {
		_ = os.RemoveAll(binDir)
	}
	if code != 0 { // make e2e-install collects the logs of the stand first, then removes it
		fmt.Fprintf(os.Stderr, "stand and machines left for inspection; remove them with: docker compose -p %s -f deploy/e2e/docker-compose.yaml -f test/install/docker-compose.override.yaml down -v; docker rm -f -v $(docker ps -aq --filter name=^%s)\n", project, machinePrefix)
		return code
	}
	if err := st.down(); err != nil {
		fmt.Fprintf(os.Stderr, "install stand: %v\n", err)
		return 1
	}
	return 0
}

// needStand skips a test with -short.
func needStand(t *testing.T) *stand {
	t.Helper()
	if st == nil {
		t.Skip("the tests install on a stand: run without -short")
	}
	return st
}
