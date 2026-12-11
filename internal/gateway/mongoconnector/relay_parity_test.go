package mongoconnector

import (
	"bytes"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
)

// stage20MaskDoc is the masking walk of stages 20 and 22 (maskDoc before
// FilterDoc): every string masked, every other value kept. It is the
// reference of TestFilterDocMaskParity.
func stage20MaskDoc(dst, doc []byte, mask func([]byte) []byte) []byte {
	start, dst := bsoncore.AppendDocumentStart(dst)
	for rest := doc[4 : len(doc)-1]; len(rest) > 0; {
		e, r, _ := bsoncore.ReadElement(rest)
		rest = r
		switch v := e.Value(); v.Type {
		case bsoncore.TypeString:
			dst = bsoncore.AppendStringElement(dst, e.Key(), string(mask([]byte(v.StringValue()))))
		case bsoncore.TypeEmbeddedDocument, bsoncore.TypeArray:
			dst = stage20MaskDoc(bsoncore.AppendHeader(dst, v.Type, e.Key()), v.Data, mask)
		default:
			dst = append(dst, e...)
		}
	}
	dst, _ = bsoncore.AppendDocumentEnd(dst, start)
	return dst
}

// maskedFrame is an OP_MSG reply of body and a kind-1 section of docs.
func maskedFrame(t *testing.T, body []byte, docs ...[]byte) mongodb.Message {
	t.Helper()
	frame := mongodb.AppendMsg(nil, 1, 7, mongodb.MoreToCome, body)
	seq := slices.Concat([]byte{1}, le32(uint32(4+len("docs")+1+len(slices.Concat(docs...)))), []byte("docs\x00"), slices.Concat(docs...)) //nolint:gosec // test frame
	frame = slices.Concat(frame, seq)
	le.PutUint32(frame, uint32(len(frame))) //nolint:gosec // test frame
	m, err := mongodb.ReadMessage(bytes.NewReader(frame))
	require.NoError(t, err)
	return m
}

// The masking of a reply through FilterDoc is byte for byte the stage-20/22
// result wherever the mask leaves non-string values alone.
func TestFilterDocMaskParity(t *testing.T) {
	row := mustMarshal(bson.D{
		{Key: "s", Value: "x " + marker + " y"}, {Key: "n", Value: int64(42)}, {Key: "f", Value: 1.5}, {Key: "ok", Value: true},
		{Key: "id", Value: bson.NewObjectID()}, {Key: "at", Value: bson.DateTime(1)}, {Key: "none", Value: nil},
		{Key: "a", Value: bson.A{marker, int32(1), bson.D{{Key: "deep", Value: bson.A{marker}}}}}, {Key: "bin", Value: bson.Binary{Data: []byte("raw")}},
		{Key: "plain", Value: "no secret here"},
	})
	body := mustMarshal(bson.D{{Key: "cursor", Value: bson.D{{Key: "firstBatch", Value: bson.A{bson.Raw(row), bson.Raw(row)}}, {Key: "id", Value: int64(0)}}}, {Key: "ok", Value: 1.0}})
	m := maskedFrame(t, body, row, row)
	want := mongodb.AppendMsg(nil, m.RequestID, m.ResponseTo, m.Flags, stage20MaskDoc(nil, m.Body, maskMarker))
	at := len(want)
	want = append(append(want, 1, 0, 0, 0, 0), "docs\x00"...)
	for _, d := range m.Seqs[0].Docs {
		want = stage20MaskDoc(want, d, maskMarker)
	}
	le.PutUint32(want[at+1:], uint32(len(want)-at-1)) //nolint:gosec // test frame
	le.PutUint32(want, uint32(len(want)))             //nolint:gosec // test frame
	got, err := maskedMsg(m, maskCell)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.NotContains(t, string(want), marker)
}

// nestedDoc is a document of n levels.
func nestedDoc(n int) []byte {
	d := bsoncore.BuildDocument(nil)
	for range n - 1 {
		d = bsoncore.BuildDocument(nil, bsoncore.AppendDocumentElement(nil, "a", d))
	}
	return d
}

// relayed is what a session of h sends the client for frame, and the error
// of the frame.
func relayed(t *testing.T, h gateway.SessionHooks, frame []byte) ([]byte, error) {
	t.Helper()
	c, up, out := relaySession(h, frame)
	_, err := c.frame(up, 7, nil)
	require.NoError(t, c.cw.Flush())
	return out.Bytes(), err
}

// Every reply ReadMessage accepts (mongodb.MaxFilterDepth levels, the
// validator's bound) passes a masked session as it passes an unmasked one:
// a change-stream event with a stored document of 100 levels, a $lookup
// join of such documents, a reply of exactly 200 levels. A deeper reply is
// refused by the validation before any walk, and nothing of it is sent.
func TestMaskedReplyDeep(t *testing.T) {
	stored := bson.Raw(nestedDoc(100))
	cursor := func(batch string, docs ...any) []byte {
		return mustMarshal(bson.D{{Key: "cursor", Value: bson.D{{Key: batch, Value: bson.A(docs)},
			{Key: "id", Value: int64(0)}, {Key: "ns", Value: "app.t"}}}, {Key: "ok", Value: 1.0}})
	}
	for name, body := range map[string][]byte{
		"change stream": cursor("nextBatch", bson.D{{Key: "operationType", Value: "insert"}, {Key: "fullDocument", Value: stored},
			{Key: "fullDocumentBeforeChange", Value: stored}}),
		"$lookup": cursor("firstBatch", bson.D{{Key: "_id", Value: 1}, {Key: "joined", Value: bson.A{bson.D{{Key: "nested", Value: bson.A{stored}}}}}}),
		"limit":   nestedDoc(mongodb.MaxFilterDepth),
	} {
		frame := mongodb.AppendMsg(nil, 1, 7, 0, body)
		for _, h := range []gateway.SessionHooks{{}, {Mask: maskMarker}} {
			out, err := relayed(t, h, frame)
			require.NoError(t, err, name)
			require.Equal(t, frame, out, "%s passes, masked %v", name, h.Mask != nil)
		}
	}
	frame := mongodb.AppendMsg(nil, 1, 7, 0, nestedDoc(mongodb.MaxFilterDepth+1))
	out, err := relayed(t, gateway.SessionHooks{}, frame)
	require.NoError(t, err)
	require.Equal(t, frame, out, "positive control: an unmasked session does not read the reply")
	out, err = relayed(t, gateway.SessionHooks{Mask: maskMarker}, frame)
	require.ErrorIs(t, err, errMalformedReply)
	require.Empty(t, out, "nothing of it reaches the client")
}

// A reply the walk cannot rebuild (masked past mongodb.MaxMessage) ends a
// masked session and nothing of it is sent.
func TestMaskedReplyUnmaskable(t *testing.T) {
	frame := mongodb.AppendMsg(nil, 1, 7, 0, mustMarshal(bson.D{{Key: "v", Value: marker}}))
	out, err := relayed(t, gateway.SessionHooks{Mask: maskMarker}, frame)
	require.NoError(t, err, "positive control: a mask that fits")
	require.NotContains(t, string(out), marker)
	huge := bytes.Repeat([]byte("x"), mongodb.MaxMessage)
	out, err = relayed(t, gateway.SessionHooks{Mask: func(p []byte) []byte {
		if bytes.Contains(p, []byte(marker)) {
			return huge
		}
		return p
	}}, frame)
	require.ErrorIs(t, err, errUnmaskableReply)
	require.Empty(t, out, "nothing of it reaches the client")
}

// numericSecret is a session secret of digits: a mask that knows it masks
// the decimal text of a number.
const numericSecret = "987654321"

// Under h.Mask a value other than a string that holds a secret becomes null
// (Ruling C12): a BinData holding marker, an int64 of numericSecret; the
// strings are masked as in stage 20/22 and the other values stay.
func TestMaskedNonStringsNull(t *testing.T) {
	mask := func(p []byte) []byte {
		return bytes.ReplaceAll(maskMarker(p), []byte(numericSecret), []byte("[masked]"))
	}
	frame := mongodb.AppendMsg(nil, 1, 7, 0, mustMarshal(bson.D{
		{Key: "s", Value: "x " + marker}, {Key: "bin", Value: bson.Binary{Data: []byte(marker)}}, {Key: "n", Value: int64(987654321)},
		{Key: "keep", Value: int64(42)}, {Key: "raw", Value: bson.Binary{Data: []byte("raw")}},
	}))
	out, err := relayed(t, gateway.SessionHooks{Mask: mask}, frame)
	require.NoError(t, err)
	m, err := mongodb.ReadMessage(bytes.NewReader(out))
	require.NoError(t, err)
	want := mustMarshal(bson.D{{Key: "s", Value: "x [masked]"}, {Key: "bin", Value: nil}, {Key: "n", Value: nil},
		{Key: "keep", Value: int64(42)}, {Key: "raw", Value: bson.Binary{Data: []byte("raw")}}})
	require.Equal(t, bson.Raw(want).String(), m.Body.String())
}
