package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A command that leaves a process behind with stdout open ends through the
// gateway as it ends without one: the same output and exit code after the same
// time, within a few seconds. A success whose output closes late stays one.
func TestKubeE2EOutputLeftOpen(t *testing.T) {
	k := startKind(t)
	front := k.login(t, "prod")
	connected, _ := k.connect(t)
	ends := []struct {
		name, then string
		code       int
	}{{"success", "", 0}, {"exit 7", "; exit 7", 7}}
	for _, bin := range []kubectlBin{k.kubectls[0], k.kubectls[len(k.kubectls)-1]} {
		for _, websocket := range []bool{true, false} {
			for _, end := range ends {
				t.Run(bin.version+"/"+protocols[websocket]+"/"+end.name, func(t *testing.T) {
					t.Parallel()
					through := func(kc kubectl) (outcome, time.Duration) {
						kc.kubectlBin, kc.websocket = bin, websocket
						start := time.Now()
						r := kc.run(t, nil, "exec", "web", "--", "sh", "-c", "sleep 30 & echo ok"+end.then)
						return r, time.Since(start)
					}
					direct, took := through(kubectl{config: k.config, home: t.TempDir()})
					require.Equal(t, "ok\n", direct.out, direct.errOut)
					require.Equal(t, end.code, direct.code, direct.errOut)
					for way, kc := range map[string]kubectl{"the front": front, "werbot connect": connected} {
						r, d := through(kc)
						t.Logf("%s: %s, directly %s", way, d.Round(100*time.Millisecond), took.Round(100*time.Millisecond))
						assert.Equal(t, direct, r, way)
						assert.InDelta(t, took.Seconds(), d.Seconds(), 5, way)
					}
				})
			}
		}
	}
}
