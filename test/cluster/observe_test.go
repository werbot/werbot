//go:build cluster || load || redteam || sshd || compat

package cluster

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Without labels ReadMetric is the sum of the name's series, with labels the
// value of one of them.
func TestReadMetricSumsSeries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `# HELP werbot_relay_streams Streams.
# TYPE werbot_relay_streams gauge
werbot_relay_streams{kind="ssh"} 4
werbot_relay_streams{kind="web"} 3
werbot_relay_streams_total{kind="web"} 100
werbot_relay_streamsx 100
werbot_tunnel_streams 2
`)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	for _, c := range []struct {
		name   string
		labels []string
		want   int64
	}{
		{"werbot_relay_streams", nil, 7},
		{"werbot_relay_streams", []string{"kind", "ssh"}, 4},
		{"werbot_tunnel_streams", nil, 2},
	} {
		n, err := ReadMetric(addr, c.name, c.labels...)
		require.NoError(t, err, "%s %v", c.name, c.labels)
		assert.Equal(t, c.want, n, "%s %v", c.name, c.labels)
	}
	for _, c := range [][]string{{"werbot_relay"}, {"werbot_relay_streams", "kind", "x"}, {"werbot_tunnel_streams", "kind", "web"}} {
		_, err := ReadMetric(addr, c[0], c[1:]...)
		require.ErrorIs(t, err, ErrNoSeries, "%v", c)
	}
}
