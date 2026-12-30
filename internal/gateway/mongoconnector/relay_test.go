package mongoconnector

import (
	"bufio"
	"bytes"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// relaySession is a session whose client is out and whose database sends frames.
func relaySession(h gateway.SessionHooks, frames []byte) (*session, *upstream, *bytes.Buffer) {
	out := &bytes.Buffer{}
	return &session{h: h, cw: bufio.NewWriter(out)}, &upstream{r: bufio.NewReader(bytes.NewReader(frames))}, out
}

func TestFrameRejectsForeignReplies(t *testing.T) {
	ok := mustMarshal(bson.D{{Key: "ok", Value: 1.0}})
	for name, frame := range map[string][]byte{
		"another request":  mongodb.AppendMsg(nil, 1, 8, 0, ok),
		"OP_REPLY":         mongodb.AppendOpReply(nil, 1, 7, ok),
		"over MaxMessage":  slices.Concat(le32(48<<20+1), le32(1), le32(7), le32(2013), le32(0)),
		"shorter than one": slices.Concat(le32(20), le32(1), le32(7), le32(2013), le32(0)),
	} {
		for _, h := range []gateway.SessionHooks{{}, {Mask: maskMarker}} {
			c, up, out := relaySession(h, frame)
			_, err := c.frame(up, 7, nil)
			require.ErrorIs(t, err, errMalformedReply, name)
			require.Zero(t, out.Len(), "nothing of it reaches the client")
		}
	}
}

func TestMaskedMsgSequences(t *testing.T) {
	doc := mustMarshal(bson.D{{Key: "v", Value: marker}, {Key: "a", Value: bson.A{marker, 1}}})
	frame := mongodb.AppendMsg(nil, 1, 7, mongodb.MoreToCome|mongodb.ChecksumPresent, mustMarshal(bson.D{{Key: "ok", Value: 1.0}}))
	seq := slices.Concat([]byte{1}, le32(uint32(4+len("docs")+1+2*len(doc))), []byte("docs\x00"), doc, doc) //nolint:gosec // test frame
	frame = slices.Concat(frame, seq, le32(0))                                                              // and a checksum
	le.PutUint32(frame, uint32(len(frame)))                                                                 //nolint:gosec // test frame
	m, err := mongodb.ReadMessage(bytes.NewReader(frame))
	require.NoError(t, err)
	out, err := maskedMsg(m, maskCell)
	require.NoError(t, err)
	got, err := mongodb.ReadMessage(bytes.NewReader(out))
	require.NoError(t, err)
	require.Equal(t, mongodb.MoreToCome, got.Flags, "moreToCome kept, the checksum dropped")
	require.Len(t, got.Seqs, 1)
	require.Len(t, got.Seqs[0].Docs, 2)
	if bytes.Contains(out, []byte(marker)) {
		t.Fatal("a sequence document reaches the client unmasked")
	}
	require.Equal(t, `{"v": "[masked]","a": ["[masked]",{"$numberInt":"1"}]}`, got.Seqs[0].Docs[1].String())
}

// bufStream is a client stream into a buffer.
type bufStream struct{ *bytes.Buffer }

func (bufStream) Close() error { return nil }

func TestFramePassesThroughReadAhead(t *testing.T) {
	doc := mustMarshal(bson.D{{Key: "v", Value: marker + strings.Repeat("x", 3*dbproxy.ReadAheadSize)}})
	first := mongodb.AppendMsg(nil, 1, 7, mongodb.MoreToCome, doc) // an exhaust stream: the next frame answers 1
	small := mongodb.AppendMsg(nil, 2, 1, 0, mustMarshal(bson.D{{Key: "ok", Value: 1.0}}))
	frames := slices.Concat(first, small)
	for _, h := range []gateway.SessionHooks{{}, {Mask: maskMarker}} {
		out := &bytes.Buffer{}
		c := &session{h: h, s: &gateway.Session{Stream: bufStream{out}}, cw: bufio.NewWriterSize(out, bufSize)}
		up := &upstream{r: bufio.NewReaderSize(iotest.HalfReader(bytes.NewReader(frames)), bufSize)} // reads end inside cw
		up.readAhead()
		r, err := c.frame(up, 7, nil)
		require.NoError(t, err)
		require.Equal(t, [2]any{int32(1), true}, [2]any{r.id, r.more})
		r2, err := c.frame(up, r.id, nil) // read from where the first frame ended
		require.NoError(t, err)
		require.Equal(t, copied{n: int64(len(small)), id: 2, whole: true}, r2)
		if h.Mask == nil {
			require.Equal(t, int64(len(first)), r.n)
			require.True(t, bytes.Equal(frames, out.Bytes()), "frames arrive as they came")
		} else {
			require.False(t, bytes.Contains(out.Bytes(), []byte(marker)), "a masked session keeps the bounded path")
		}
		_ = up.ra.Close()
	}
}
