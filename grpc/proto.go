package grpc

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

func renderFile(file protoreflect.FileDescriptor) []byte {
	var out strings.Builder
	out.WriteString("syntax = \"proto3\";\n")
	if file.Package() != "" {
		fmt.Fprintf(&out, "\npackage %s;\n", file.Package())
	}
	if file.Imports().Len() > 0 {
		out.WriteByte('\n')
		for i := 0; i < file.Imports().Len(); i++ {
			fmt.Fprintf(&out, "import %q;\n", file.Imports().Get(i).Path())
		}
	}
	for i := 0; i < file.Messages().Len(); i++ {
		out.WriteByte('\n')
		renderMessage(&out, file.Messages().Get(i), "")
	}
	for i := 0; i < file.Services().Len(); i++ {
		s := file.Services().Get(i)
		fmt.Fprintf(&out, "\nservice %s {\n", s.Name())
		for j := 0; j < s.Methods().Len(); j++ {
			m := s.Methods().Get(j)
			stream := ""
			if m.IsStreamingServer() {
				stream = "stream "
			}
			fmt.Fprintf(&out, "  rpc %s (.%s) returns (%s.%s);\n", m.Name(), m.Input().FullName(), stream, m.Output().FullName())
		}
		out.WriteString("}\n")
	}
	return []byte(out.String())
}

func renderMessage(out *strings.Builder, m protoreflect.MessageDescriptor, indent string) {
	fmt.Fprintf(out, "%smessage %s {\n", indent, m.Name())
	for i := 0; i < m.Messages().Len(); i++ {
		if msg := m.Messages().Get(i); !msg.IsMapEntry() {
			renderMessage(out, msg, indent+"  ")
		}
	}
	for i := 0; i < m.Fields().Len(); i++ {
		f := m.Fields().Get(i)
		typ := protoType(f)
		switch {
		case f.IsMap():
			typ = fmt.Sprintf("map<%s, %s>", protoType(f.MapKey()), protoType(f.MapValue()))
		case f.IsList():
			typ = "repeated " + typ
		case f.HasOptionalKeyword():
			typ = "optional " + typ
		}
		fmt.Fprintf(out, "%s  %s %s = %d;\n", indent, typ, f.Name(), f.Number())
	}
	fmt.Fprintf(out, "%s}\n", indent)
}

func protoType(f protoreflect.FieldDescriptor) string {
	if msg := f.Message(); msg != nil {
		return "." + string(msg.FullName())
	}
	return f.Kind().String()
}
