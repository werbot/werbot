package modules

import (
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// MutatingOption names the method option of EE settings changes. EE declares
// it; the core finds it by name, so Community has none.
const MutatingOption = "werbot.ee.v1.mutating"

// MutatingProcedures returns the procedures "/<service>/<method>" of the
// werbot.ee.* packages in files whose MutatingOption is true. Options are
// parsed again with types, so files loaded before the extension count too.
// Without the extension in types the map is empty.
func MutatingProcedures(files *protoregistry.Files, types *protoregistry.Types) map[string]bool {
	out := map[string]bool{}
	xt, err := types.FindExtensionByName(MutatingOption)
	if err != nil {
		return out
	}
	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(fd.Package()), "werbot.ee.") {
			return true
		}
		for i := range fd.Services().Len() {
			addMutating(out, fd.Services().Get(i), xt, types)
		}
		return true
	})
	return out
}

func addMutating(out map[string]bool, sd protoreflect.ServiceDescriptor, xt protoreflect.ExtensionType, types *protoregistry.Types) {
	for i := range sd.Methods().Len() {
		md := sd.Methods().Get(i)
		if mutating(md, xt, types) {
			out["/"+string(sd.FullName())+"/"+string(md.Name())] = true
		}
	}
}

// mutating reads the option of md. Options that cannot be read count as
// mutating: the method is frozen after expiry (fail-closed, Ruling T4-d).
func mutating(md protoreflect.MethodDescriptor, xt protoreflect.ExtensionType, types *protoregistry.Types) bool {
	raw, err := proto.Marshal(md.Options())
	if err != nil {
		return true
	}
	opts := &descriptorpb.MethodOptions{}
	if err := (proto.UnmarshalOptions{Resolver: types}).Unmarshal(raw, opts); err != nil {
		return true
	}
	return opts.ProtoReflect().Get(xt.TypeDescriptor()).Bool()
}
