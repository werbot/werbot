// Package modulestest builds the werbot.ee.v1 proto descriptors module
// tests register. Only tests import it.
package modulestest

import (
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// File is werbot/ee/v1/<name>.proto: the option werbot.ee.v1.mutating
// (51001), the message M and service{Get, Set [(werbot.ee.v1.mutating) =
// true], extra...}. Set carries the option as an unknown field, as a file
// loaded before its extension.
func File(name, service string, extra ...*descriptorpb.MethodDescriptorProto) *descriptorpb.FileDescriptorProto {
	setOpts := &descriptorpb.MethodOptions{}
	setOpts.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 51001, protowire.VarintType), 1))
	return &descriptorpb.FileDescriptorProto{
		Name: proto.String("werbot/ee/v1/" + name + ".proto"), Package: proto.String("werbot.ee.v1"), Syntax: proto.String("proto3"),
		Dependency:  []string{"google/protobuf/descriptor.proto"},
		MessageType: []*descriptorpb.DescriptorProto{{Name: proto.String("M")}},
		Extension: []*descriptorpb.FieldDescriptorProto{{
			Name: proto.String("mutating"), Number: proto.Int32(51001), Extendee: proto.String(".google.protobuf.MethodOptions"),
			Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			JsonName: proto.String("mutating"),
		}},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: proto.String(service),
			Method: append([]*descriptorpb.MethodDescriptorProto{Method("Get", nil), Method("Set", setOpts)}, extra...)}},
	}
}

// Method is name(M) returns (M) with opts.
func Method(name string, opts *descriptorpb.MethodOptions) *descriptorpb.MethodDescriptorProto {
	return &descriptorpb.MethodDescriptorProto{Name: proto.String(name), InputType: proto.String(".werbot.ee.v1.M"),
		OutputType: proto.String(".werbot.ee.v1.M"), Options: opts}
}

// Register adds the file fdp to files and its option to types; its
// dependencies resolve from protoregistry.GlobalFiles.
func Register(files *protoregistry.Files, types *protoregistry.Types, fdp *descriptorpb.FileDescriptorProto) error {
	fd, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	if err == nil {
		err = files.RegisterFile(fd)
	}
	if err == nil {
		err = types.RegisterExtension(dynamicpb.NewExtensionType(fd.Extensions().Get(0)))
	}
	return err
}
