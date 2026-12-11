package mongodb

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"unsafe"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Synthetic PII (Ruling C29): a published card-network test PAN and an
// example.com address.
const (
	testPAN   = "4111111111111111"
	testEmail = "bob@example.com"
)

// identity is a cell that changes nothing.
func identity(_ string, v []byte) ([]byte, error) { return v, nil }

// maskPII is a cell that masks testPAN and testEmail in any value.
func maskPII(_ string, v []byte) ([]byte, error) {
	v = bytes.ReplaceAll(v, []byte(testPAN), []byte("[pan]"))
	return bytes.ReplaceAll(v, []byte(testEmail), []byte("[email]")), nil
}

func decimal(t *testing.T, s string) bson.Decimal128 {
	t.Helper()
	d, err := bson.ParseDecimal128(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// sameSlice reports whether a and b are the same bytes in memory.
func sameSlice(a, b []byte) bool {
	return unsafe.SliceData(a) == unsafe.SliceData(b) && len(a) == len(b) //nolint:gosec // compares addresses only
}

// Every value reaches cell: strings, JavaScript and symbols are rewritten in
// their type, numbers and every other value are set to null when cell
// changes them, at any depth; untouched values stay as they were.
func TestFilterDoc(t *testing.T) {
	oid := bson.NewObjectID()
	in := doc(t, bson.D{
		{Key: "name", Value: "bob"}, {Key: "card", Value: testPAN}, {Key: "n", Value: int64(4111111111111111)},
		{Key: "f", Value: 4111111111111111.0}, {Key: "dec", Value: decimal(t, testPAN)}, {Key: "small", Value: int32(7)},
		{Key: "tags", Value: bson.A{testPAN, "ok"}}, {Key: "nested", Value: bson.D{{Key: "email", Value: testEmail}}},
		{Key: "js", Value: bson.JavaScript("f('" + testPAN + "')")}, {Key: "sym", Value: bson.Symbol(testPAN)},
		{Key: "bin", Value: bson.Binary{Data: []byte(testPAN)}}, {Key: "id", Value: oid},
	})
	want := doc(t, bson.D{
		{Key: "name", Value: "bob"}, {Key: "card", Value: "[pan]"}, {Key: "n", Value: nil},
		{Key: "f", Value: nil}, {Key: "dec", Value: nil}, {Key: "small", Value: int32(7)},
		{Key: "tags", Value: bson.A{"[pan]", "ok"}}, {Key: "nested", Value: bson.D{{Key: "email", Value: "[email]"}}},
		{Key: "js", Value: bson.JavaScript("f('[pan]')")}, {Key: "sym", Value: bson.Symbol("[pan]")},
		{Key: "bin", Value: nil}, {Key: "id", Value: oid},
	})
	clean := doc(t, bson.D{{Key: "name", Value: "bob"}, {Key: "small", Value: int32(7)}, {Key: "id", Value: oid}})
	out, err := FilterDoc(clean, maskPII) // positive control: nothing to mask
	if err != nil || !sameSlice(out, clean) {
		t.Fatalf("a clean document is not returned as it came: %v", err)
	}
	out, err = FilterDoc(in, maskPII)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, want) {
		t.Fatalf("filtered\n%v\nwant\n%v", bson.Raw(out), bson.Raw(want))
	}
}

// cell sees each value under its field name (an array element under the
// array's), numbers as decimal text and other values as their raw bytes.
func TestFilterDocCells(t *testing.T) {
	in := doc(t, bson.D{
		{Key: "name", Value: "bob"}, {Key: "n", Value: int64(-42)}, {Key: "i", Value: int32(7)}, {Key: "f", Value: 1.5},
		{Key: "big", Value: 4111111111111111.0}, {Key: "dec", Value: decimal(t, "12.50")},
		{Key: "tags", Value: bson.A{"x", bson.D{{Key: "k", Value: "y"}}}}, {Key: "nested", Value: bson.D{{Key: "email", Value: testEmail}}},
		{Key: "t", Value: true}, {Key: "none", Value: nil},
	})
	var got []string
	out, err := FilterDoc(in, func(field string, v []byte) ([]byte, error) {
		got = append(got, field+"="+string(v))
		return v, nil
	})
	if err != nil || !sameSlice(out, in) {
		t.Fatalf("an unchanged document is not the same slice: %v", err)
	}
	want := []string{"name=bob", "n=-42", "i=7", "f=1.5", "big=4111111111111111", "dec=12.50",
		"tags=x", "k=y", "email=" + testEmail, "t=\x01", "none="}
	if !slices.Equal(got, want) {
		t.Fatalf("cells %q, want %q", got, want)
	}
}

// A document nested deeper than MaxFilterDepth (the validator's maxDepth)
// is an error, one at the limit is walked.
func TestFilterDocDepth(t *testing.T) {
	for _, arrays := range []bool{false, true} {
		limit := MaxFilterDepth
		if _, err := FilterDoc(nested(limit, arrays), identity); err != nil {
			t.Fatalf("depth %d arrays %v: %v", limit, arrays, err)
		}
		if _, err := FilterDoc(nested(limit+1, arrays), identity); !errors.Is(err, errFilterDepth) {
			t.Fatalf("depth %d arrays %v: err %v, want errFilterDepth", limit+1, arrays, err)
		}
	}
}

// An error of cell and a malformed document end the walk with an error.
func TestFilterDocErrors(t *testing.T) {
	in := doc(t, bson.D{{Key: "name", Value: "bob"}, {Key: "nested", Value: bson.D{{Key: "card", Value: testPAN}}}})
	boom := errors.New("cell failed")
	if _, err := FilterDoc(in, func(field string, v []byte) ([]byte, error) {
		if field == "card" {
			return nil, boom
		}
		return v, nil
	}); !errors.Is(err, boom) {
		t.Fatalf("err %v, want the cell's", err)
	}
	badString := slices.Clone(in)
	badString[4+1+len("name")+1] = 0xff // the string's length
	for name, b := range map[string][]byte{
		"empty": nil, "short length": in[:len(in)-1], "no terminator": append(in[:len(in)-1:len(in)-1], 1),
		"cut element": slices.Concat(le32(4+3+1), []byte{0x02, 'a', 0}, []byte{0}), "bad string": badString,
	} {
		if _, err := FilterDoc(b, identity); !errors.Is(err, errFilterMalformed) {
			t.Errorf("%s: err %v, want errFilterMalformed", name, err)
		}
	}
}
