package app

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

func zipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(b)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// envelope is the frame of gRPC for a message; flag 1 is a compressed one.
func envelope(flag byte, b []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{flag}, uint32(len(b))), b...) //nolint:gosec // a call of a few bytes
}

// heldProtocols are the ways to send a call besides the JSON of TestHeldBodies.
var heldProtocols = map[string]struct {
	contentType, key, value string // a header beside the content type
	zip, enveloped, onlyH2  bool
}{
	"connect gzip":  {"application/proto", "Content-Encoding", "gzip", true, false, false},
	"grpc":          {"application/grpc+proto", "Te", "trailers", false, true, true},
	"grpc gzip":     {"application/grpc+proto", "Grpc-Encoding", "gzip", true, true, true},
	"grpc-web":      {"application/grpc-web+proto", "X-Grpc-Web", "1", false, true, false},
	"grpc-web gzip": {"application/grpc-web+proto", "Grpc-Encoding", "gzip", true, true, false},
}

// TestHeldProtocols: in every protocol a call whose role is taken away while its body is
// held before its first byte, in the middle or before its end is refused and writes
// nothing. The same call of organization B, held as long, is served.
func TestHeldProtocols(t *testing.T) {
	r := startAgentRig(t)
	s := &stack{url: r.base, pool: r.pool, sys: r.sys}
	var a uuid.UUID
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT id FROM organization").Scan(&a))
	b := dbtest.Org(t, r.pool)
	for name, p := range heldProtocols {
		for _, h2 := range []bool{false, true} {
			if p.onlyH2 && !h2 {
				continue
			}
			for cut, part := range map[string]int{"start": 0, "middle": 1, "end": 2} {
				label := name + ", HTTP/1.1, " + cut
				if h2 {
					label = name + ", HTTP/2, " + cut
				}
				t.Run(label, func(t *testing.T) {
					t.Parallel()
					send := func(org uuid.UUID, lose string) (written int, refused bool) {
						u, team := dbtest.User(t, r.pool, org, principal.RoleAdmin), uuid.NewString()
						body, err := proto.Marshal(&werbotv1.CreateTeamRequest{Name: team})
						require.NoError(t, err)
						flag := byte(0)
						if p.zip {
							body, flag = zipped(t, body), 1
						}
						if p.enveloped {
							body = envelope(flag, body)
						}
						at := len(body) * part / 2
						pr, pw := io.Pipe()
						go func() {
							_, _ = pw.Write(body[:at])
							time.Sleep(pastRecheck / 4) // the server has begun
							_, err := r.sys.Exec(t.Context(), lose, u)
							assert.NoError(t, err)
							time.Sleep(pastRecheck)
							_, _ = pw.Write(body[at:])
							_ = pw.Close()
						}()
						req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.url+createTeam, pr)
						require.NoError(t, err)
						req.Header.Set("Content-Type", p.contentType)
						req.Header.Set(p.key, p.value)
						res, err := ownConnection(t, clientIn(t, r.sys, org, u), h2).Do(req)
						require.NoError(t, err)
						defer res.Body.Close()
						answer, err := io.ReadAll(res.Body)
						require.NoError(t, err)
						refused = res.StatusCode == http.StatusUnauthorized || res.Header.Get("Grpc-Status") == "16" ||
							res.Trailer.Get("Grpc-Status") == "16" || strings.Contains(strings.ToLower(string(answer)), "grpc-status: 16")
						return s.count(t, "SELECT count(*) FROM team WHERE name = $1 AND org_id = $2", team, org), refused
					}
					written, refused := send(a, "UPDATE membership SET role = 'member' WHERE user_id = $1")
					assert.True(t, refused)
					assert.Zero(t, written)
					written, refused = send(b, "SELECT $1::uuid")
					assert.False(t, refused, "organization B")
					assert.Equal(t, 1, written, "organization B")
				})
			}
		}
	}
}
