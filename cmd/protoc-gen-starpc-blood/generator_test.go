package main

import (
	"bytes"
	"flag"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/aperturerobotics/protobuf-go-lite/types/descriptorpb"
	pluginpb "github.com/aperturerobotics/protobuf-go-lite/types/pluginpb"
)

// update rewrites the checked-in Blood files that these tests compare.
var update = flag.Bool("update", false, "rewrite the generated Blood files under blood/")

// echoProto is the import path of echo.proto.
const echoProto = "github.com/aperturerobotics/starpc/echo/echo.proto"

// rpcLine matches one method declaration of a proto file.
var rpcLine = regexp.MustCompile(`(?m)^\s*rpc (\w+)\((stream )?([\w.]+)\) returns \((stream )?([\w.]+)\);`)

// messages declares messages by name.
func messages(names ...string) []*descriptorpb.DescriptorProto {
	out := make([]*descriptorpb.DescriptorProto, 0, len(names))
	for _, name := range names {
		out = append(out, &descriptorpb.DescriptorProto{Name: &name})
	}
	return out
}

// newMethodDesc declares a method.
func newMethodDesc(name, input, output string, clientStreaming, serverStreaming bool) *descriptorpb.MethodDescriptorProto {
	return &descriptorpb.MethodDescriptorProto{
		Name:            &name,
		InputType:       &input,
		OutputType:      &output,
		ClientStreaming: &clientStreaming,
		ServerStreaming: &serverStreaming,
	}
}

// protoFile declares a file with one service, or none when service is empty.
func protoFile(name, pkg, service string, msgs []*descriptorpb.DescriptorProto, methods ...*descriptorpb.MethodDescriptorProto) *descriptorpb.FileDescriptorProto {
	file := &descriptorpb.FileDescriptorProto{Name: &name, Package: &pkg, MessageType: msgs}
	if service != "" {
		file.Service = []*descriptorpb.ServiceDescriptorProto{{Name: &service, Method: methods}}
	}
	return file
}

// echoRequest returns the request protoc sends for echo.proto. It reads the
// methods from the real file, so that a changed service changes the output.
func echoRequest(t *testing.T) *pluginpb.CodeGeneratorRequest {
	// Read the declared methods.
	t.Helper()
	source, err := os.ReadFile("../../echo/echo.proto")
	if err != nil {
		t.Fatal(err)
	}
	var methods []*descriptorpb.MethodDescriptorProto
	for _, m := range rpcLine.FindAllStringSubmatch(string(source), -1) {
		methods = append(methods, newMethodDesc(m[1], qualify(m[3]), qualify(m[5]), m[2] != "", m[4] != ""))
	}
	if want := strings.Count(string(source), "\n  rpc "); len(methods) != want || want == 0 {
		t.Fatalf("parsed %d methods of echo.proto, want %d", len(methods), want)
	}

	// Declare the messages of echo.proto and its imports.
	return &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{echoProto},
		ProtoFile: []*descriptorpb.FileDescriptorProto{
			protoFile("rpcstream.proto", "rpcstream", "", messages("RpcStreamPacket")),
			protoFile("google/protobuf/empty.proto", "google.protobuf", "", messages("Empty")),
			protoFile(echoProto, "echo", "Echoer", messages("EchoMsg"), methods...),
		},
	}
}

// qualify returns the full name of a type named in echo.proto.
func qualify(name string) string {
	if strings.HasPrefix(name, ".") {
		return name
	}
	return ".echo." + name
}

// checkGenerated compares content with the checked-in file at path.
func checkGenerated(t *testing.T, path, content string) {
	// Rewrite the file when asked.
	t.Helper()
	if *update {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Report a stale file with the command that refreshes it.
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if content != string(want) {
		t.Fatalf("%s is stale: run go test ./cmd/protoc-gen-starpc-blood -update", path)
	}
}

// TestGenerateEcho checks the bindings that the Blood echo tests compile and
// run, through the encoded request and response that protoc exchanges.
func TestGenerateEcho(t *testing.T) {
	// Run the plugin on an encoded request.
	data, err := echoRequest(t).MarshalVT()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(bytes.NewReader(data), &out); err != nil {
		t.Fatal(err)
	}
	resp := &pluginpb.CodeGeneratorResponse{}
	if err := resp.UnmarshalVT(out.Bytes()); err != nil {
		t.Fatal(err)
	}

	// Expect one file beside the schema.
	if len(resp.File) != 1 {
		t.Fatalf("generated %d files, want 1", len(resp.File))
	}
	if got, want := resp.File[0].GetName(), "github.com/aperturerobotics/starpc/echo/echo_srpc.pb.blood"; got != want {
		t.Fatalf("generated %q, want %q", got, want)
	}
	checkGenerated(t, "../../blood/echo/echo_srpc.pb.blood", resp.File[0].GetContent())
}

// TestGenerateNames checks names that need qualifying, joining or escaping.
func TestGenerateNames(t *testing.T) {
	// Nest a message and use keywords as a package segment and a method.
	outer := messages("Outer")
	outer[0].NestedType = messages("Inner")
	req := &pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{"api.proto", "types.proto"},
		ProtoFile: []*descriptorpb.FileDescriptorProto{
			protoFile("types.proto", "my.type", "", outer),
			protoFile("api.proto", "my.api", "HTTPProxy", messages("Req"),
				newMethodDesc("GetURLPath", ".my.api.Req", ".my.type.Outer.Inner", false, false),
				newMethodDesc("Match", ".my.type.Outer", ".my.api.Req", true, false),
				newMethodDesc("New", ".my.api.Req", ".my.api.Req", false, false),
				newMethodDesc("watch_all", ".my.api.Req", ".my.api.Req", false, true),
			),
		},
	}
	resp, err := generate(req)
	if err != nil {
		t.Fatal(err)
	}

	// A file without services generates nothing.
	if len(resp.File) != 1 {
		t.Fatalf("generated %d files, want 1", len(resp.File))
	}
	content := resp.File[0].GetContent()
	for _, want := range []string{
		"namespace my.api\n",
		"pub const HTTP_PROXY_SERVICE_ID: str = \"my.api.HTTPProxy\"\n",
		"pub fn HTTPProxyClient.get_url_path(c: HTTPProxyClient, request: Req) -> my.r#type.Outer_Inner fails { starpc.Error } {\n",
		"pub fn HTTPProxyClient.r#match(c: HTTPProxyClient) -> HTTPProxyMatchCall fails { starpc.Error } {\n",
		"pub fn HTTPProxyClient.new_(c: HTTPProxyClient, request: Req) -> Req fails { starpc.Error } {\n",
		"fn watch_all(move request: Req, move stream: HTTPProxyWatchAllStream) fails { starpc.Error }\n",
		"\"GetURLPath\" => {\n",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("generated output lacks %q", want)
		}
	}
}

// TestGenerateEmptyService checks that a service without methods has only a name.
func TestGenerateEmptyService(t *testing.T) {
	// Generate a service in a file without a package.
	resp, err := generate(&pluginpb.CodeGeneratorRequest{
		FileToGenerate: []string{"quiet.proto"},
		ProtoFile:      []*descriptorpb.FileDescriptorProto{protoFile("quiet.proto", "", "Quiet", nil)},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Expect the constant and nothing that would have no use.
	want := `// Code generated by protoc-gen-starpc-blood. DO NOT EDIT.
// source: quiet.proto

/// QUIET_SERVICE_ID is the wire name of the Quiet service.
pub const QUIET_SERVICE_ID: str = "Quiet"
`
	if got := resp.File[0].GetContent(); got != want {
		t.Fatalf("generated:\n%s\nwant:\n%s", got, want)
	}
}

// TestGenerateErrors checks requests that have no valid Blood output.
func TestGenerateErrors(t *testing.T) {
	msgs := messages("Msg")
	tests := []struct {
		// name describes the case.
		name string
		// files are the descriptors in the request for a.proto.
		files []*descriptorpb.FileDescriptorProto
		// want is part of the error.
		want string
	}{
		{"missing file", nil, "missing descriptor"},
		{"unknown message", []*descriptorpb.FileDescriptorProto{
			protoFile("a.proto", "a", "S", msgs, newMethodDesc("Call", ".a.Msg", ".a.Gone", false, false)),
		}, "unknown message type \".a.Gone\""},
		{"colliding methods", []*descriptorpb.FileDescriptorProto{
			protoFile("a.proto", "a", "S", msgs,
				newMethodDesc("GetURL", ".a.Msg", ".a.Msg", false, false),
				newMethodDesc("GetUrl", ".a.Msg", ".a.Msg", false, false)),
		}, "both become get_url"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := generate(&pluginpb.CodeGeneratorRequest{FileToGenerate: []string{"a.proto"}, ProtoFile: tc.files})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one containing %q", err, tc.want)
			}
		})
	}
}
