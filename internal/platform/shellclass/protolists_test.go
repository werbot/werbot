package shellclass_test

import (
	"testing"

	"buf.build/go/protovalidate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/werbot/werbot/internal/platform/shellclass"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// validateClasses validates only the classes field of a new message like m
// that holds classes.
func validateClasses(t *testing.T, m proto.Message, classes ...string) error {
	t.Helper()
	msg := m.ProtoReflect().New()
	field := msg.Descriptor().Fields().ByName("classes")
	require.NotNil(t, field)
	list := msg.Mutable(field).List()
	for _, c := range classes {
		list.Append(protoreflect.ValueOfString(c))
	}
	only := protovalidate.FilterFunc(func(_ protoreflect.Message, d protoreflect.Descriptor) bool {
		return d == msg.Descriptor() || d == field
	})
	return protovalidate.Validate(msg.Interface(), protovalidate.WithFilter(only))
}

// Every class of Classes passes the validation of each message with a class
// list, all eight together too; an unknown one is refused.
func TestClassListsMatchProto(t *testing.T) {
	var all []string
	for _, c := range shellclass.Classes() {
		all = append(all, string(c))
	}
	for _, m := range []proto.Message{
		&werbotv1.CreateCommandRuleRequest{}, &werbotv1.UpdateCommandRuleRequest{}, &werbotv1.CreateClassRuleRequest{},
		&gatewayv1.RecordDenialRequest{}, &gatewayv1.Denial{}, &gatewayv1.StartSessionRequest{},
		&gatewayv1.EndSessionRequest{},
	} {
		name := string(m.ProtoReflect().Descriptor().Name())
		assert.NoError(t, validateClasses(t, m, all...), name)
		assert.Error(t, validateClasses(t, m, "bogus"), name)
	}
}
