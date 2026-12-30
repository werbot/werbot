package tenancy

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/pkg/werbot/werbottest"
)

// TestTenancyCoversAllRPC: every werbot.v1 method has a case or a public
// reason, and every registration names a method.
func TestTenancyCoversAllRPC(t *testing.T) {
	Covered(t)
}

// TestUncoveredBothDirections: a method without a registration and a
// registration without a method are both reported.
func TestUncoveredBothDirections(t *testing.T) {
	ms := methods()
	m := ms["/werbot.v1.SystemService/GetFeatures"]
	require.NotNil(t, m, "control: the registry has werbot.v1")
	require.Empty(t, uncovered(map[string]protoreflect.MethodDescriptor{procedure(m): m}, map[string]entry{procedure(m): {fn: Auto}}))

	errs := uncovered(map[string]protoreflect.MethodDescriptor{procedure(m): m}, map[string]entry{"/werbot.v1.SystemService/Gone": {fn: Auto}})
	assert.EqualError(t, errors.Join(errs...), "tenancy: no case for /werbot.v1.SystemService/GetFeatures\n"+
		"tenancy: unknown procedure /werbot.v1.SystemService/Gone")
}

// TestRegisterRefusesDuplicatesAndEmptyReasons: a second registration of a
// procedure, a nil case and a public method without a reason panic.
func TestRegisterRefusesDuplicatesAndEmptyReasons(t *testing.T) {
	isolate(t)
	Case("/werbot.v1.ResourceService/DeleteResource", Auto)
	Case("/werbot.v1.SystemService/GetFeatures", Auto)
	assert.PanicsWithValue(t, "tenancy: duplicate case for /werbot.v1.SystemService/GetFeatures", func() {
		Public("/werbot.v1.SystemService/GetFeatures", "no session")
	})
	assert.PanicsWithValue(t, "tenancy: nil case for /werbot.v1.SystemService/GetVersion", func() {
		Case("/werbot.v1.SystemService/GetVersion", nil)
	})
	assert.PanicsWithValue(t, "tenancy: public /werbot.v1.SystemService/GetVersion without a reason", func() {
		Public("/werbot.v1.SystemService/GetVersion", "")
	})
}

// TestAutoCheckDetectsLeak: Auto fails when A's call with B's ids is not
// refused, answers with B's name or ids or changes B's data, or when the
// control with A's ids is refused for its ids.
func TestAutoCheckDetectsLeak(t *testing.T) {
	b := trace{name: "b-0123abcd", ids: []string{"0198a0b0-0000-7000-8000-000000000001", "0198a0b0-0000-7000-8000-000000000002"}}
	same := map[string]string{"resource": "x", "users": "y"}
	notFound := outcome{err: connect.NewError(connect.CodeNotFound, errors.New("resource not found"))}
	ok := outcome{body: `{"features":[]}`}
	cases := map[string]struct {
		attack, control outcome
		after           map[string]string
		want            string
	}{
		"refused, unchanged, control ok": {attack: notFound, control: ok, after: same},
		"ok without B, control ok":       {attack: ok, control: ok, after: same},
		"answer with B's id":             {attack: outcome{body: `{"id":"` + b.ids[0] + `"}`}, control: ok, after: same, want: "carries B's " + b.ids[0]},
		"answer with B's second id":      {attack: outcome{body: `{"id":"` + b.ids[1] + `"}`}, control: ok, after: same, want: "carries B's " + b.ids[1]},
		"answer with B's name":           {attack: outcome{body: `{"name":"b-0123abcd"}`}, control: ok, after: same, want: "carries B's b-0123abcd"},
		"error names B": {attack: outcome{err: connect.NewError(connect.CodeFailedPrecondition, errors.New("b-0123abcd is locked"))},
			control: ok, after: same, want: "names B"},
		"NotFound naming B": {attack: outcome{err: connect.NewError(connect.CodeNotFound, errors.New("resource b-0123abcd not found"))},
			control: ok, after: same, want: "names B"},
		"attack Unauthenticated":   {attack: outcome{err: connect.NewError(connect.CodeUnauthenticated, nil)}, control: ok, after: same, want: "with B's ids"},
		"not refused":              {attack: outcome{err: connect.NewError(connect.CodeInternal, errors.New("boom"))}, control: ok, after: same, want: "with B's ids"},
		"ok, B changed":            {attack: ok, control: ok, after: map[string]string{"resource": "z", "users": "y"}, want: "B's data changed in resource"},
		"B gained a table":         {attack: notFound, control: ok, after: map[string]string{"resource": "x", "users": "y", "lock": "w"}, want: "changed in lock"},
		"control InvalidArgument":  {attack: notFound, control: outcome{err: connect.NewError(connect.CodeInvalidArgument, errors.New("id"))}, after: same, want: "control with A's ids"},
		"B lost a table":           {attack: notFound, control: ok, after: map[string]string{"resource": "x"}, want: "changed in users"},
		"control PermissionDenied": {attack: notFound, control: outcome{err: connect.NewError(connect.CodePermissionDenied, nil)}, after: same, want: "control with A's ids"},
		"control NotFound":         {attack: notFound, control: notFound, after: same, want: "control with A's ids"},
		"control Unimplemented":    {attack: notFound, control: outcome{err: connect.NewError(connect.CodeUnimplemented, nil)}, after: same, want: "control with A's ids"},
		"control Internal":         {attack: notFound, control: outcome{err: connect.NewError(connect.CodeInternal, nil)}, after: same, want: "control with A's ids"},
		"control Unavailable":      {attack: notFound, control: outcome{err: connect.NewError(connect.CodeUnavailable, nil)}, after: same, want: "control with A's ids"},
		"control other error":      {attack: notFound, control: outcome{err: connect.NewError(connect.CodeFailedPrecondition, errors.New("no gateway"))}, after: same},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := autoCheck(c.attack, c.control, same, c.after, b)
			if c.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, c.want)
		})
	}
}

// TestTraceOfIsB: the trace of an Env is B's name and every id of B and of
// B's seeds, and nothing of A.
func TestTraceOfIsB(t *testing.T) {
	a := werbottest.Tenant{ID: uuid.New(), Name: "a-00000001", Resource: uuid.New(), Owner: uuid.New()}
	b := werbottest.Tenant{ID: uuid.New(), Name: "b-00000002", Resource: uuid.New(), Owner: uuid.New(), Team: uuid.New()}
	seed := uuid.New()
	bIDs := idMap(b)
	bIDs["ResourceService.GetResource.seed_id"] = seed
	got := traceOf(Env{A: a, B: b, AIDs: idMap(a), BIDs: bIDs})
	assert.Equal(t, b.Name, got.name)
	for _, id := range append(b.IDs(), seed) {
		assert.Contains(t, got.ids, id.String())
	}
	for _, id := range a.IDs() {
		assert.NotContains(t, got.ids, id.String())
	}
}

// isolate gives the test an empty registry and restores the one of the
// package's cases afterwards.
func isolate(t *testing.T) {
	saved := cases
	cases = map[string]entry{}
	t.Cleanup(func() { cases = saved })
}
