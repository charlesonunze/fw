package generator

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
)

func TestCheckProtoToolsReportsMissingTools(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	err := checkProtoTools()
	if err == nil {
		t.Fatal("checkProtoTools() error = nil, want missing tools error")
	}
	if want := "missing protoc: install it from https://protobuf.dev/installation/"; !strings.Contains(err.Error(), want) {
		t.Errorf("checkProtoTools() error %q, want it to contain %q", err, want)
	}
}

func TestNewProtoRequiresModule(t *testing.T) {
	t.Chdir(t.TempDir())

	err := NewProto(io.Discard, "user", "example.com/app")
	if err == nil {
		t.Fatal("NewProto() error = nil, want missing module error")
	}
	if _, statErr := os.Stat(filepath.Join("proto", "user", "v1", "user.proto")); !os.IsNotExist(statErr) {
		t.Fatalf("proto file created without module; stat error = %v", statErr)
	}
}

// The project has no go.mod to read the plugins' versions from, so each
// command fails once it has written the proto file.
func TestFailedGRPCGenerationLeavesNothingBehind(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake protoc is a shell script")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "protoc"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Chdir(t.TempDir())
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	before := snapshotFiles(t)
	for name, run := range map[string]func() error{
		"NewModule": func() error {
			return NewModule(io.Discard, "order", "example.com/app", ModuleConfig{Transport: ModuleTransportGRPC})
		},
		"NewProto": func() error { return NewProto(io.Discard, "user", "example.com/app") },
		"AddTransport": func() error {
			return AddTransport(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportGRPC})
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "read go.mod") {
			t.Errorf("%s() error = %v, want a missing go.mod", name, err)
		}
		if after := snapshotFiles(t); !equalSnapshots(before, after) {
			t.Errorf("%s() left files behind: %v, want %v", name, slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
		}
	}
}

func TestNewProtoRefusesASymlinkedProtoDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), "proto"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := NewProto(io.Discard, "user", "example.com/app"); err == nil || !strings.Contains(err.Error(), "contains a symlink") {
		t.Fatalf("NewProto() error = %v, want a symlink error", err)
	}
}

func TestNewProtoRejectsUnsafeInputBeforeCheckingTools(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())

	if err := NewProto(io.Discard, "../user", "example.com/app"); err == nil {
		t.Fatal("NewProto() error = nil, want invalid module name error")
	}
	if _, err := os.Lstat("proto"); !os.IsNotExist(err) {
		t.Fatalf("proto directory created for invalid name; stat error = %v", err)
	}
}

func TestGenerateProtoSkipsFilesItCantGenerate(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	writeFixture(t, filepath.Join("proto", "notes.proto"), `syntax = "proto3";`)
	writeFixture(t, filepath.Join("proto", "google", "api", "annotations.proto"),
		"syntax = \"proto3\";\n\noption go_package = \"google.golang.org/genproto/googleapis/api/annotations;annotations\";\n")

	var output bytes.Buffer
	err := GenerateProto(&output, "example.com/app")
	if err == nil || !strings.Contains(err.Error(), "no .proto files under proto/ have a go_package in example.com/app") {
		t.Fatalf("GenerateProto() error = %v, want no files to generate", err)
	}
	for _, want := range []string{
		"skip   " + filepath.Join("proto", "notes.proto") + ": it has no go_package option",
		"skip   " + filepath.Join("proto", "google", "api", "annotations.proto") +
			": its Go package google.golang.org/genproto/googleapis/api/annotations isn't in example.com/app",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, output.String())
		}
	}
}

func TestGenerateProtoWithoutAProtoDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	err := GenerateProto(io.Discard, "example.com/app")
	if err == nil || !strings.Contains(err.Error(), "run 'fw gen proto <module>' to create a proto file") {
		t.Fatalf("GenerateProto() error = %v, want how to create a proto file", err)
	}
}

func TestGenerateProtoRefusesANonRegularProtoFile(t *testing.T) {
	target := filepath.Join(t.TempDir(), "user.proto")
	writeFixture(t, target, userProto)
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	if err := os.MkdirAll(filepath.Join("proto", "user", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join("proto", "user", "v1", "user.proto")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	err := GenerateProto(io.Discard, "example.com/app")
	if err == nil || !strings.Contains(err.Error(), "refuse to read non-regular file") {
		t.Fatalf("GenerateProto() error = %v, want a non-regular file error before the tool check", err)
	}
}

func TestGenerateProtoRegeneratesEveryProtoFile(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26\n")
	// A file where fw v0.5 put it, two files for one module with any names,
	// and a vendored file whose Go code is in another module.
	writeFixture(t, filepath.Join("proto", "user.proto"), userProto)
	writeFixture(t, filepath.Join("proto", "order", "v1", "order.proto"), `syntax = "proto3";

package order.v1;

option go_package = "example.com/app/internal/modules/order/pb;orderpb";

service OrderService {
  rpc GetOrder(GetOrderRequest) returns (GetOrderResponse);
}

message GetOrderRequest {
  string id = 1;
}

message GetOrderResponse {
  string id = 1;
}
`)
	writeFixture(t, filepath.Join("proto", "order", "v1", "order_events.proto"), `syntax = "proto3";

package order.v1;

option go_package = "example.com/app/internal/modules/order/pb;orderpb";

message OrderCreated {
  string id = 1;
}
`)
	writeFixture(t, filepath.Join("proto", "google", "api", "annotations.proto"),
		"syntax = \"proto3\";\n\noption go_package = \"google.golang.org/genproto/googleapis/api/annotations;annotations\";\n")

	var output bytes.Buffer
	if err := GenerateProto(&output, "example.com/app"); err != nil {
		t.Fatalf("GenerateProto() error = %v\n%s", err, output.String())
	}
	for _, path := range []string{
		filepath.Join("internal", "modules", "user", "pb", "user.pb.go"),
		filepath.Join("internal", "modules", "order", "pb", "order.pb.go"),
		filepath.Join("internal", "modules", "order", "pb", "order_grpc.pb.go"),
		filepath.Join("internal", "modules", "order", "pb", "order_events.pb.go"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("generated file %q: %v", path, err)
		}
	}
	if !strings.Contains(output.String(), "skip   "+filepath.Join("proto", "google", "api", "annotations.proto")) {
		t.Errorf("output doesn't skip the vendored file:\n%s", output.String())
	}
}

func TestNewProtoRefusesAModuleThatHasAProtoFile(t *testing.T) {
	for _, path := range []string{
		filepath.Join("proto", "user", "v1", "user.proto"),
		filepath.Join("proto", "user.proto"),
	} {
		t.Run(path, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("PATH", t.TempDir())
			if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, path, userProto)

			err := NewProto(io.Discard, "user", "example.com/app")
			if want := fmt.Sprintf("proto file %q already exists", path); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("NewProto() error = %v, want %q", err, want)
			}
		})
	}
}

// userProto is a proto file as fw v0.5 wrote it, in proto/user.proto.
const userProto = `syntax = "proto3";

package user.v1;

option go_package = "example.com/app/internal/modules/user/pb;userpb";

message User {
  string id = 1;
}
`

func TestProtoTemplateUsesModulePath(t *testing.T) {
	data := templateData{names: names{Package: "user", Dir: "user", Pascal: "User", Kebab: "user"}, ModulePath: "example.com/app"}
	proto, err := render("user.proto", protoFileTmpl, data)
	if err != nil {
		t.Fatalf("render() error = %v", err)
	}
	want := `option go_package = "example.com/app/internal/modules/user/pb;userpb";`
	if !strings.Contains(string(proto.content), want) {
		t.Errorf("generated proto missing %q:\n%s", want, proto.content)
	}
}

func TestNewProtoGeneratesPrefixedFiles(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26\n")

	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if err := NewProto(io.Discard, "user", "example.com/app"); err != nil {
		t.Fatalf("NewProto() error = %v", err)
	}

	for _, path := range []string{
		filepath.Join("proto", "user", "v1", "user.proto"),
		filepath.Join("internal", "modules", "user", "pb", "user.pb.go"),
		filepath.Join("internal", "modules", "user", "pb", "user_grpc.pb.go"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("generated file %q: %v", path, err)
		}
	}

	generated := filepath.Join("internal", "modules", "user", "pb", "user.pb.go")
	if err := os.Remove(generated); err != nil {
		t.Fatal(err)
	}
	if err := GenerateProto(io.Discard, "example.com/app"); err != nil {
		t.Fatalf("GenerateProto() error = %v", err)
	}
	if _, err := os.Stat(generated); err != nil {
		t.Fatalf("regenerating did not recreate %s: %v", generated, err)
	}
}

func TestProtocPluginsComeFromGoMod(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping go get in short mode")
	}
	t.Setenv("GOWORK", "off")
	t.Chdir(t.TempDir())
	// A project that already builds with an older protobuf runtime.
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26\n\nrequire google.golang.org/protobuf v1.36.11\n")
	writeFixture(t, "app.go", "package app\n\nimport _ \"google.golang.org/protobuf/proto\"\n")
	if err := runGo(".", "mod", "tidy"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	flags, err := protocPluginFlags(&out)
	if err != nil {
		t.Fatalf("protocPluginFlags() error = %v", err)
	}
	if want := "  edit   go mod (tool protoc-gen-go, protoc-gen-go-grpc)\n"; out.String() != want {
		t.Errorf("protocPluginFlags() printed %q, want %q", out.String(), want)
	}
	content, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	file, err := modfile.Parse("go.mod", content, nil)
	if err != nil {
		t.Fatal(err)
	}
	var tools []string
	for _, tool := range file.Tool {
		tools = append(tools, tool.Path)
	}
	slices.Sort(tools)
	if want := []string{protocGenGoGRPC, protocGenGo}; !slices.Equal(tools, want) {
		t.Errorf("go.mod tools = %v, want %v", tools, want)
	}
	versions := requirements(t, "go.mod")
	if got := versions["google.golang.org/protobuf"]; got != "v1.36.11" {
		t.Errorf("go.mod requires protobuf %s, want the project's v1.36.11 kept", got)
	}
	if got := versions["google.golang.org/grpc/cmd/protoc-gen-go-grpc"]; got != protocGenGoGRPCVersion {
		t.Errorf("go.mod requires protoc-gen-go-grpc %s, want %s", got, protocGenGoGRPCVersion)
	}
	if len(flags) != 2 {
		t.Fatalf("protocPluginFlags() = %q, want one flag per plugin", flags)
	}
	for i, name := range []string{"protoc-gen-go", "protoc-gen-go-grpc"} {
		plugin, ok := strings.CutPrefix(flags[i], "--plugin="+name+"=")
		if !ok {
			t.Fatalf("flag %q doesn't name %s", flags[i], name)
		}
		if info, err := os.Stat(plugin); err != nil || info.Mode()&0o111 == 0 {
			t.Errorf("%s at %s isn't an executable file: %v", name, plugin, err)
		}
	}

	// The second run finds the tools and adds nothing.
	out.Reset()
	if _, err := protocPluginFlags(&out); err != nil {
		t.Fatalf("protocPluginFlags() again: %v", err)
	}
	if out.Len() > 0 {
		t.Errorf("protocPluginFlags() again printed %q, want nothing", out.String())
	}
}
