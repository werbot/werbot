package mongoconnector

import (
	"encoding/base64"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	mongodbv1 "github.com/werbot/werbot/gen/werbot/connector/mongodb/v1"
	"github.com/werbot/werbot/internal/connector/mongodb"
)

// impostor is a database that accepts any SCRAM proof and answers with a
// server signature it cannot know: the gateway must not log in to it.
func impostor(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close() //nolint:errcheck // test server
		for {
			m, err := mongodb.ReadMessage(nc)
			if err != nil {
				return
			}
			if _, err := nc.Write(mongodb.AppendMsg(nil, 1, m.RequestID, 0, impostorReply(m.Body))); err != nil {
				return
			}
		}
	}()
	return ln.Addr().String()
}

func impostorReply(body bson.Raw) []byte {
	e, _ := body.IndexErr(0)
	_, p, _ := body.Lookup("payload").BinaryOK()
	switch e.Key() {
	case "saslStart":
		nonce := string(p[strings.Index(string(p), "r=")+2:])
		first := "r=" + nonce + "server,s=" + base64.StdEncoding.EncodeToString([]byte("salt")) + ",i=4096"
		return mustMarshal(bson.D{{Key: "conversationId", Value: 1}, {Key: "done", Value: false}, {Key: "payload", Value: bson.Binary{Data: []byte(first)}}, {Key: "ok", Value: 1.0}})
	case "saslContinue":
		final := "v=" + base64.StdEncoding.EncodeToString(make([]byte, 32))
		return mustMarshal(bson.D{{Key: "conversationId", Value: 1}, {Key: "done", Value: true}, {Key: "payload", Value: bson.Binary{Data: []byte(final)}}, {Key: "ok", Value: 1.0}})
	}
	return mustMarshal(bson.D{{Key: "isWritablePrimary", Value: true}, {Key: "maxWireVersion", Value: 25}, {Key: "ok", Value: 1.0}})
}

func TestMongoScramServerSignature(t *testing.T) {
	host, port, _ := net.SplitHostPort(impostor(t))
	p, _ := strconv.Atoi(port)
	cfg := &mongodbv1.Config{Host: host, Port: uint32(p), TlsMode: "disable", AuthDb: "admin"} //nolint:gosec // a listener port
	_, err := dialUpstream(t.Context(), tcpDial, cfg, "app", passwordSecret(marker))
	require.ErrorContains(t, err, "authentication failed", "a server that cannot prove it knows the credential is refused")
}
