package modules

import (
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
)

// The method options of EE. EE declares them; the core finds them by name, so
// Community has none.
const (
	// MutatingOption marks a settings change.
	MutatingOption = "werbot.ee.v1.mutating"
	// WithoutFeatureOption marks a method that is also served to an
	// organization whose plan lacks the feature: its handler only reads or
	// removes then.
	WithoutFeatureOption = "werbot.ee.v1.without_feature"
	// SupportOption marks a method that support access may call.
	SupportOption = "werbot.ee.v1.support"
)

// MutatingProcedures returns the procedures whose MutatingOption is true.
// Options that cannot be read count as mutating: the method is frozen after
// expiry (fail-closed, Ruling T4-d).
func MutatingProcedures(files *protoregistry.Files, types *protoregistry.Types) map[string]bool {
	return optionProcedures(files, types, MutatingOption, true)
}

// WithoutFeatureProcedures returns the procedures whose WithoutFeatureOption
// is true. Options that cannot be read open nothing.
func WithoutFeatureProcedures(files *protoregistry.Files, types *protoregistry.Types) map[string]bool {
	return optionProcedures(files, types, WithoutFeatureOption, false)
}

// SupportProcedures returns the procedures whose SupportOption is true. Options that
// cannot be read open nothing.
func SupportProcedures(files *protoregistry.Files, types *protoregistry.Types) map[string]bool {
	return optionProcedures(files, types, SupportOption, false)
}

// optionProcedures returns the procedures "/<service>/<method>" of the
// werbot.ee.* packages in files whose bool option is true; one whose options
// cannot be read counts as unreadable. Options are parsed again with types, so
// files loaded before the extension count too. Without the extension in types
// the map is empty.
func optionProcedures(files *protoregistry.Files, types *protoregistry.Types, option protoreflect.FullName, unreadable bool) map[string]bool {
	out := map[string]bool{}
	xt, err := types.FindExtensionByName(option)
	if err != nil {
		return out
	}
	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(fd.Package()), "werbot.ee.") {
			return true
		}
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				md := sd.Methods().Get(j)
				on, err := optionOf(md, xt, types)
				if on || err != nil && unreadable {
					out["/"+string(sd.FullName())+"/"+string(md.Name())] = true
				}
			}
		}
		return true
	})
	return out
}

// optionOf reads the bool option xt of md.
func optionOf(md protoreflect.MethodDescriptor, xt protoreflect.ExtensionType, types *protoregistry.Types) (bool, error) {
	raw, err := proto.Marshal(md.Options())
	if err != nil {
		return false, err
	}
	opts := &descriptorpb.MethodOptions{}
	if err := (proto.UnmarshalOptions{Resolver: types}).Unmarshal(raw, opts); err != nil {
		return false, err
	}
	return opts.ProtoReflect().Get(xt.TypeDescriptor()).Bool(), nil
}
