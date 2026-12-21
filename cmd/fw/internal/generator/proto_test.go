package generator

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckProtoToolsReportsMissingTools(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	err := checkProtoTools()
	if err == nil {
		t.Fatal("checkProtoTools() error = nil, want missing tools error")
	}
	for _, tool := range []string{"protoc", "protoc-gen-go", "protoc-gen-go-grpc"} {
		if !strings.Contains(err.Error(), tool) {
			t.Errorf("checkProtoTools() error %q does not mention %s", err, tool)
		}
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
	if err == nil || !strings.Contains(err.Error(), "refuse to generate from non-regular proto file") {
		t.Fatalf("GenerateProto() error = %v, want a non-regular file error before the tool check", err)
	}
}

func TestGenerateProtoRegeneratesEveryProtoFile(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	t.Chdir(t.TempDir())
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
	path := filepath.Join(t.TempDir(), "user.proto")
	data := protoData{names: names{Package: "user", Dir: "user", Pascal: "User", Kebab: "user"}, ModulePath: "example.com/app"}
	if err := writeTemplate(path, protoFileTmpl, data); err != nil {
		t.Fatalf("writeTemplate() error = %v", err)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", path, err)
	}
	want := `option go_package = "example.com/app/internal/modules/user/pb;userpb";`
	if !strings.Contains(string(content), want) {
		t.Errorf("generated proto missing %q:\n%s", want, content)
	}
}

func TestNewProtoGeneratesPrefixedFiles(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	t.Chdir(t.TempDir())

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
