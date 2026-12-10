package mongodb

import (
	"fmt"
	"os"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Hot-path budget of FilterDoc (Ruling C31): a 16 KiB reply walked with a
// cell that changes nothing.
const (
	budgetFilterMBps = 200
	hotAttempts      = 3 // ponytail: noise of shared CI runners, as hotpath.Attempts
)

// replyDoc is a find reply of about 16 KiB: a cursor whose firstBatch holds
// documents of every common value type.
func replyDoc(t testing.TB) []byte {
	t.Helper()
	var batch bson.A
	for i := range 52 {
		batch = append(batch, bson.D{
			{Key: "_id", Value: bson.NewObjectID()}, {Key: "name", Value: fmt.Sprintf("user %d", i)}, {Key: "email", Value: testEmail},
			{Key: "age", Value: int32(30 + i)}, {Key: "balance", Value: 1234.5 + float64(i)}, {Key: "n", Value: int64(i) << 40},
			{Key: "tags", Value: bson.A{"a", "b", "c"}}, {Key: "created", Value: bson.DateTime(1_700_000_000_000)}, {Key: "active", Value: true},
			{Key: "address", Value: bson.D{{Key: "city", Value: "Springfield"}, {Key: "street", Value: "Evergreen Terrace 742"}, {Key: "zip", Value: "12345"}}},
			{Key: "note", Value: "a note of some length to make the document look like data"},
		})
	}
	return doc(t, bson.D{{Key: "cursor", Value: bson.D{{Key: "firstBatch", Value: batch}, {Key: "id", Value: int64(0)}, {Key: "ns", Value: "app.users"}}}, {Key: "ok", Value: 1.0}})
}

func BenchmarkFilterDoc(b *testing.B) {
	d := replyDoc(b)
	b.SetBytes(int64(len(d)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := FilterDoc(d, identity); err != nil {
			b.Fatal(err)
		}
	}
}

// TestHotPathMongoFilterDoc holds the budget of FilterDoc on the 16 KiB
// reply: 0 allocs/op always; with HOT_BUDGET=1 (make bench-hot, alone) also
// at least budgetFilterMBps, best of hotAttempts.
func TestHotPathMongoFilterDoc(t *testing.T) {
	d := replyDoc(t)
	if len(d) < 16<<10 {
		t.Fatalf("reply of %d bytes, want at least 16 KiB", len(d))
	}
	if n := testing.AllocsPerRun(100, func() { _, _ = FilterDoc(d, identity) }); n != 0 {
		t.Fatalf("%v allocs per unchanged document, want 0", n)
	}
	if os.Getenv("HOT_BUDGET") != "1" {
		t.Skip("set HOT_BUDGET=1 to measure the throughput budget (make bench-hot)")
	}
	var results []string
	for range hotAttempts {
		r := testing.Benchmark(BenchmarkFilterDoc)
		mbps := float64(r.Bytes) * float64(r.N) / r.T.Seconds() / 1e6
		result := fmt.Sprintf("FilterDoc %.0f MB/s, %v/op, %d allocs/op (budget %d MB/s, 0 allocs)",
			mbps, time.Duration(r.NsPerOp()), r.AllocsPerOp(), budgetFilterMBps)
		t.Log(result)
		if mbps >= budgetFilterMBps && r.AllocsPerOp() == 0 {
			return
		}
		results = append(results, result)
	}
	t.Fatalf("no attempt met the budget: %v", results)
}
