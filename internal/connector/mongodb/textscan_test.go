package mongodb

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// scanBelowText fails when the scan of d exceeds its relaxed Extended JSON:
// the scan must stay a lower bound, or valid texts would be refused.
func scanBelowText(t testing.TB, d []byte) {
	t.Helper()
	var s textScan
	if !s.doc(d, false) {
		return
	}
	out, err := bson.MarshalExtJSON(bson.Raw(d), false, false)
	if err == nil && s.n > len(out) {
		t.Fatalf("scan %d > text %d: %s", s.n, len(out), out)
	}
}

func TestTextScanLowerBound(t *testing.T) {
	oid := bson.ObjectID{1}
	dec, _ := bson.ParseDecimal128("0")
	for _, v := range []any{
		0.0, 1e300, -5e-324, int32(0), int64(-1), true, false, nil, bson.Undefined{}, bson.MinKey{}, bson.MaxKey{},
		oid, bson.DateTime(0), bson.DateTime(-1 << 62), dec, bson.Timestamp{}, bson.Binary{}, bson.Binary{Data: []byte("ab")},
		bson.Binary{Subtype: 2, Data: []byte("abcd")}, bson.Regex{}, bson.Regex{Pattern: `a"\`, Options: "i"},
		bson.JavaScript(""), bson.Symbol("\x01"), bson.CodeWithScope{Code: "", Scope: bson.D{}},
		bson.DBPointer{DB: `a"b`, Pointer: oid}, "", "\x00\x1f\"\\\n ", bson.D{}, bson.A{}, bson.A{1, bson.A{}, ""},
		bson.D{{Key: "", Value: bson.D{{Key: "\n", Value: 1}}}},
	} {
		scanBelowText(t, doc(t, bson.D{{Key: "", Value: v}}))
		scanBelowText(t, doc(t, bson.D{{Key: "k\"", Value: bson.A{v, v}}, {Key: "x", Value: v}}))
	}
}
