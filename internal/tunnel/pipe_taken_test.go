package tunnel

import (
	"testing"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// Reports of taken input go to the function of OnTaken in their order with the
// data and never end a Read; without one they are skipped.
func TestStreamReportsTaken(t *testing.T) {
	for _, listens := range []bool{true, false} {
		b, rt := newRealtimeBench(t, nil)
		st := dialStream(t, b.instance(t, b.org, uuid.New()), openFrame(uuid.NewString()))
		c := rt.nextBridge(t)
		var got []uint32
		if listens {
			c.p.OnTaken(func(n uint32) { got = append(got, n) })
		}
		for _, f := range []*gatewayv1.StreamFrame{takenFrame(0), takenFrame(7), dataFrame([]byte("out"))} {
			if err := st.Send(&gatewayv1.StreamRequest{Frame: f}); err != nil {
				t.Fatal(err)
			}
		}
		if data, _, _, _, err := c.p.Read(); err != nil || string(data) != "out" {
			t.Fatalf("Read = %q, %v; want out", data, err)
		}
		if listens && (len(got) != 2 || got[0] != 0 || got[1] != 7) {
			t.Fatalf("reports %v, want 0 and 7", got)
		}
	}
}

func takenFrame(n uint32) *gatewayv1.StreamFrame {
	return &gatewayv1.StreamFrame{Frame: &gatewayv1.StreamFrame_InputTaken{InputTaken: n}}
}
