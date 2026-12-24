package modules

import (
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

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

// withoutFeatureFile is werbot/ee/v1/<name>.proto: the options mutating
// (51001) and without_feature (51002) and <service>{Get, Set [mutating],
// Delete [without_feature], Both [mutating, without_feature], Bad}. The value
// of without_feature of Bad is missing. The options are unknown fields, as in
// a file loaded before its extensions.
func withoutFeatureFile(name, service string) *descriptorpb.FileDescriptorProto {
	set := func(raw []byte, n protowire.Number) []byte {
		return protowire.AppendVarint(protowire.AppendTag(raw, n, protowire.VarintType), 1)
	}
	method := func(name string, raw []byte) *descriptorpb.MethodDescriptorProto {
		opts := &descriptorpb.MethodOptions{}
		opts.ProtoReflect().SetUnknown(raw)
		return modulestest.Method(name, opts)
	}
	fdp := modulestest.File(name, service, method("Delete", set(nil, 51002)), method("Both", set(set(nil, 51001), 51002)),
		method("Bad", protowire.AppendTag(nil, 51002, protowire.VarintType)))
	ext := proto.CloneOf(fdp.GetExtension()[0])
	ext.Name, ext.JsonName, ext.Number = new("without_feature"), new("withoutFeature"), new(int32(51002))
	fdp.Extension = append(fdp.Extension, ext)
	return fdp
}

// registerWithoutFeature returns registries with the TestService of
// withoutFeatureFile and both options.
func registerWithoutFeature(t *testing.T) (*protoregistry.Files, *protoregistry.Types) {
	t.Helper()
	files, types := new(protoregistry.Files), new(protoregistry.Types)
	require.NoError(t, modulestest.Register(files, types, withoutFeatureFile("test", "TestService")))
	fd, err := files.FindFileByPath("werbot/ee/v1/test.proto")
	require.NoError(t, err)
	require.NoError(t, types.RegisterExtension(dynamicpb.NewExtensionType(fd.Extensions().Get(1))))
	return files, types
}

func TestWithoutFeatureProcedures(t *testing.T) {
	files, types := registerWithoutFeature(t)
	other := withoutFeatureFile("other", "OtherService") // the options on a service outside werbot.ee.*
	other.Package, other.Extension = new("acme.v1"), nil
	for _, m := range other.GetService()[0].GetMethod() {
		m.InputType, m.OutputType = new(".acme.v1.M"), new(".acme.v1.M")
	}
	fd, err := protodesc.NewFile(other, protoregistry.GlobalFiles)
	require.NoError(t, err)
	require.NoError(t, files.RegisterFile(fd))

	assert.Equal(t, map[string]bool{deleteProc: true, bothProc: true}, WithoutFeatureProcedures(files, types),
		"unreadable options open nothing")
	assert.Equal(t, map[string]bool{setProc: true, bothProc: true, badProc: true}, MutatingProcedures(files, types),
		"unreadable options freeze")
	assert.Empty(t, WithoutFeatureProcedures(files, new(protoregistry.Types)), "no extension: empty map")
}

// TestSupportProcedures: only a method with the option support is open to support: not
// one without it, one whose option is false, nor one whose options cannot be read.
func TestSupportProcedures(t *testing.T) {
	const support = 51003
	method := func(name string, raw []byte) *descriptorpb.MethodDescriptorProto {
		opts := &descriptorpb.MethodOptions{}
		opts.ProtoReflect().SetUnknown(raw)
		return modulestest.Method(name, opts)
	}
	tag := slices.Clip(protowire.AppendTag(nil, support, protowire.VarintType))
	fdp := modulestest.File("test", "TestService", method("List", protowire.AppendVarint(tag, 1)), method("Off", protowire.AppendVarint(tag, 0)), method("Bad", tag))
	ext := proto.CloneOf(fdp.GetExtension()[0])
	ext.Name, ext.JsonName, ext.Number = new("support"), new("support"), new(int32(support))
	fdp.Extension = append(fdp.Extension, ext)
	files, types := new(protoregistry.Files), new(protoregistry.Types)
	require.NoError(t, modulestest.Register(files, types, fdp))
	assert.Empty(t, SupportProcedures(files, types), "no extension: nothing is open")
	fd, err := files.FindFileByPath("werbot/ee/v1/test.proto")
	require.NoError(t, err)
	require.NoError(t, types.RegisterExtension(dynamicpb.NewExtensionType(fd.Extensions().Get(1))))

	assert.Equal(t, map[string]bool{"/werbot.ee.v1.TestService/List": true}, SupportProcedures(files, types))
	assert.Empty(t, SupportProcedures(protoregistry.GlobalFiles, protoregistry.GlobalTypes), "Community: nothing is open")
}

// registerLinked adds the LinkedService of withoutFeatureFile to the global
// registries, once per process (go test -count). It leaves out the option
// mutating: TestMutatingProcedures expects none there.
var registerLinked = sync.OnceValue(func() error {
	fdp := withoutFeatureFile("linked", "LinkedService")
	fdp.Extension = fdp.GetExtension()[1:]
	return modulestest.Register(protoregistry.GlobalFiles, protoregistry.GlobalTypes, fdp)
})

// TestNewReadsWithoutFeature: a host without Config.WithoutFeature takes the
// options of the services linked into the server.
func TestNewReadsWithoutFeature(t *testing.T) {
	require.NoError(t, registerLinked())
	assert.Equal(t, map[string]bool{"/werbot.ee.v1.LinkedService/Delete": true, "/werbot.ee.v1.LinkedService/Both": true},
		New(Config{}, nil).cfg.WithoutFeature)
	own := map[string]bool{deleteProc: true}
	assert.Equal(t, own, New(Config{WithoutFeature: own}, nil).cfg.WithoutFeature)
}
