package modules

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// eeFile builds werbot/ee/v1/test.proto: the mutating option and
// TestService{Get, Set [(werbot.ee.v1.mutating) = true], Bad}. Set carries
// the option as an unknown field, as a file loaded before its extension; Bad
// carries a truncated one that cannot be parsed.
func eeFile(t *testing.T) *descriptorpb.FileDescriptorProto {
	t.Helper()
	setOpts := &descriptorpb.MethodOptions{}
	setOpts.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 51001, protowire.VarintType), 1))
	badOpts := &descriptorpb.MethodOptions{}
	badOpts.ProtoReflect().SetUnknown(protowire.AppendTag(nil, 51001, protowire.VarintType)) // value missing
	method := func(name string, opts *descriptorpb.MethodOptions) *descriptorpb.MethodDescriptorProto {
		return &descriptorpb.MethodDescriptorProto{Name: proto.String(name), InputType: proto.String(".werbot.ee.v1.M"),
			OutputType: proto.String(".werbot.ee.v1.M"), Options: opts}
	}
	return &descriptorpb.FileDescriptorProto{
		Name: proto.String("werbot/ee/v1/test.proto"), Package: proto.String("werbot.ee.v1"), Syntax: proto.String("proto3"),
		Dependency:  []string{"google/protobuf/descriptor.proto"},
		MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("M")}},
		Extension: []*descriptorpb.FieldDescriptorProto{{
			Name: proto.String("mutating"), Number: proto.Int32(51001), Extendee: proto.String(".google.protobuf.MethodOptions"),
			Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			JsonName: proto.String("mutating"),
		}},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name: proto.String("TestService"), Method: []*descriptorpb.MethodDescriptorProto{
				method("Get", nil), method("Set", setOpts), method("Bad", badOpts),
			},
		}},
	}
}

func TestMutatingProcedures(t *testing.T) {
	fd, err := protodesc.NewFile(eeFile(t), protoregistry.GlobalFiles)
	require.NoError(t, err)
	files := new(protoregistry.Files)
	require.NoError(t, files.RegisterFile(fd))
	types := new(protoregistry.Types)
	require.NoError(t, types.RegisterExtension(dynamicpb.NewExtensionType(fd.Extensions().Get(0))))

	assert.Equal(t, map[string]bool{setProc: true, "/werbot.ee.v1.TestService/Bad": true}, MutatingProcedures(files, types),
		"unreadable options fail closed")
	assert.Empty(t, MutatingProcedures(files, new(protoregistry.Types)), "no extension: empty map")
	assert.Empty(t, MutatingProcedures(protoregistry.GlobalFiles, protoregistry.GlobalTypes), "Community: empty map")
}
