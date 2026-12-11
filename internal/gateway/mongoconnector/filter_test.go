package mongoconnector

import (
	"bytes"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/werbot/werbot/internal/connector/mongodb"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mongoconnector/mongotest"
)

// testPAN is a published card-network test number (Ruling C29).
const testPAN = "4111111111111111"

// panFilter is a session filter that masks testPAN in every cell ("[pan]"),
// records the fields it was asked about and whether it ever got the
// resource secret (marker).
type panFilter struct {
	mu     sync.Mutex
	fields []string
	secret atomic.Bool
}

func (*panFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }
func (*panFilter) JSON(v []byte) ([]byte, error)   { return v, nil }

func (f *panFilter) Cell(field string, v []byte) []byte {
	f.mu.Lock()
	f.fields = append(f.fields, field)
	f.mu.Unlock()
	if bytes.Contains(v, []byte(marker)) {
		f.secret.Store(true)
	}
	return bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]"))
}

func (f *panFilter) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fields)
}

// maskCell is maskMarker as a mongodb.FilterDoc cell.
func maskCell(_ string, v []byte) ([]byte, error) { return maskMarker(v), nil }

// panReply answers find with a batch holding testPAN as a string and an
// int64, and any other command with an error whose message holds it.
func panReply(cmd bson.Raw) bson.Raw {
	if _, err := cmd.LookupErr("find"); err != nil {
		return mustMarshal(bson.D{{Key: "ok", Value: 0.0}, {Key: "errmsg", Value: "bad value " + testPAN}, {Key: "code", Value: int32(2)}})
	}
	doc := bson.D{{Key: "name", Value: "bob"}, {Key: "card", Value: testPAN}, {Key: "n", Value: int64(4111111111111111)},
		{Key: "tags", Value: bson.A{testPAN}}, {Key: "small", Value: int32(7)}}
	return mustMarshal(bson.D{{Key: "cursor", Value: bson.D{{Key: "firstBatch", Value: bson.A{doc}}, {Key: "id", Value: int64(0)},
		{Key: "ns", Value: "app.t"}}}, {Key: "ok", Value: 1.0}})
}

// Under a filter every value of a reply passes it: strings masked in place,
// a number holding a PAN becomes null, error documents too; an unfiltered
// session gets the reply as the database sent it.
func TestMongoRepliesFiltered(t *testing.T) {
	db := startDB(t, mongotest.Options{Reply: panReply})
	plain := run(t, listenGW(t, gwOpts{db: db}).conn(t), 1, find)
	require.Contains(t, plain.String(), testPAN, "positive control")

	sf := &panFilter{}
	g := listenGW(t, gwOpts{db: db, hooks: gateway.SessionHooks{Filter: gateway.NewFilter(sf)}})
	nc := g.conn(t)
	got := run(t, nc, 1, find)
	require.NotContains(t, got.String(), testPAN)
	batch := got.Lookup("cursor", "firstBatch").Array().Index(0).Document()
	require.Equal(t, "[pan]", batch.Lookup("card").StringValue())
	require.Equal(t, bson.TypeNull, batch.Lookup("n").Type, "a number holding a PAN")
	require.Equal(t, int32(7), batch.Lookup("small").Int32())
	require.Equal(t, "[pan]", batch.Lookup("tags", "0").StringValue())
	require.Contains(t, sf.seen(), "card")
	require.Contains(t, sf.seen(), "tags", "array elements under the array's field")

	e := run(t, nc, 2, bson.D{{Key: "count", Value: "t"}, {Key: "$db", Value: "app"}})
	require.Equal(t, "bad value [pan]", e.Lookup("errmsg").StringValue(), "an error document")
}

// A filtered session still refuses a reply frame other than OP_MSG (a
// compressed one): nothing of it reaches the client (C15).
func TestMongoFilteredCompressedReplyRefused(t *testing.T) {
	ok := mustMarshal(bson.D{{Key: "ok", Value: 1.0}})
	h := gateway.SessionHooks{Filter: gateway.NewFilter(&panFilter{})}
	out, err := relayed(t, h, mongodb.AppendMsg(nil, 1, 7, 0, ok))
	require.NoError(t, err, "positive control")
	require.NotEmpty(t, out)
	inner := mongodb.AppendMsg(nil, 1, 7, 0, ok)
	frame := slices.Concat(le32(uint32(16+9+len(inner)-16)), le32(1), le32(7), le32(uint32(mongodb.OpCompressed)), //nolint:gosec // test frame
		le32(uint32(mongodb.OpMsg)), le32(uint32(len(inner)-16)), []byte{0}, inner[16:]) //nolint:gosec // test frame
	out, err = relayed(t, h, frame)
	require.ErrorIs(t, err, errMalformedReply)
	require.Empty(t, out)
}

// A filter error ends the session: nothing of the reply reaches the client
// and the filter stays failed.
func TestMongoFilterFailure(t *testing.T) {
	f := gateway.NewFilter(&panicFilter{})
	out, err := relayed(t, gateway.SessionHooks{Filter: f}, mongodb.AppendMsg(nil, 1, 7, 0, mustMarshal(bson.D{{Key: "v", Value: "x"}})))
	require.ErrorIs(t, err, gateway.ErrFilterFailed)
	require.Empty(t, out)
	_, err = f.Cell("v", []byte("x"))
	require.ErrorIs(t, err, gateway.ErrFilterFailed)
}

// panicFilter panics on every cell.
type panicFilter struct{ panFilter }

func (*panicFilter) Cell(string, []byte) []byte { panic("module bug") }

// Under h.Mask and a filter a value goes through the mask first: the filter
// never gets the secret the mask removes (Ruling T3-b).
func TestMongoFilterAfterMask(t *testing.T) {
	frame := mongodb.AppendMsg(nil, 1, 7, 0, mustMarshal(bson.D{{Key: "v", Value: testPAN + " " + marker}}))
	sf := &panFilter{}
	out, err := relayed(t, gateway.SessionHooks{Filter: gateway.NewFilter(sf)}, frame)
	require.NoError(t, err)
	require.Contains(t, string(out), "[pan] "+marker, "positive control: the filter gets what it is given")
	require.True(t, sf.secret.Load())

	sf = &panFilter{}
	out, err = relayed(t, gateway.SessionHooks{Mask: maskMarker, Filter: gateway.NewFilter(sf)}, frame)
	require.NoError(t, err)
	require.Contains(t, string(out), "[pan] [masked]")
	require.False(t, sf.secret.Load(), "the filter never got the secret")
}
