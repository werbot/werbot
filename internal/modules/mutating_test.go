package modules

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/werbot/werbot/internal/modules/modulestest"
)

// TestMutatingProcedures reads werbot/ee/v1/test.proto: TestService{Get,
// Set [(werbot.ee.v1.mutating) = true], Bad}; Bad carries a truncated
// option that cannot be parsed.
func TestMutatingProcedures(t *testing.T) {
	badOpts := &descriptorpb.MethodOptions{}
	badOpts.ProtoReflect().SetUnknown(protowire.AppendTag(nil, 51001, protowire.VarintType)) // value missing
	files, types := new(protoregistry.Files), new(protoregistry.Types)
	require.NoError(t, modulestest.Register(files, types, modulestest.File("test", "TestService", modulestest.Method("Bad", badOpts))))

	assert.Equal(t, map[string]bool{setProc: true, "/werbot.ee.v1.TestService/Bad": true}, MutatingProcedures(files, types),
		"unreadable options fail closed")
	assert.Empty(t, MutatingProcedures(files, new(protoregistry.Types)), "no extension: empty map")
	assert.Empty(t, MutatingProcedures(protoregistry.GlobalFiles, protoregistry.GlobalTypes), "Community: empty map")
}
