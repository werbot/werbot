package tunnel

import (
	"slices"
	"strings"
	"testing"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// A probe result carries the warnings and the version of the resource check.
// The request validation puts no bound on them: it would refuse the whole
// heartbeat for one value, so the store cuts them instead.
func TestHeartbeatHealthCheck(t *testing.T) {
	in := &gatewayv1.ResourceHealth{ResourceId: uuid.NewString(), Ok: true, CheckedAt: timestamppb.Now(),
		Warnings: slices.Repeat([]string{strings.Repeat("w", 200)}, 100), Version: strings.Repeat("v", 200)}
	if err := protovalidate.Validate(in); err != nil {
		t.Fatalf("validate: %v", err)
	}
	got, dropped := heartbeatHealth([]*gatewayv1.ResourceHealth{in})
	if dropped != 0 || len(got) != 1 {
		t.Fatalf("got %d dropped %d", len(got), dropped)
	}
	if !slices.Equal(got[0].Warnings, in.Warnings) || got[0].Version != in.Version {
		t.Fatalf("health %+v", got[0])
	}
}
