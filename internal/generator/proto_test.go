package generator

import (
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

func TestGenerateProtoValidatesAllFilesBeforeCheckingTools(t *testing.T) {
	for _, path := range []string{
		filepath.Join("proto", "User", "v1", "User.proto"),
		filepath.Join("proto", "user", "v1", "account.proto"),
	} {
		t.Run(path, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("PATH", t.TempDir())
			writeFixture(t, path, `syntax = "proto3";`)

			err := GenerateProto(io.Discard)
			if err == nil || !strings.Contains(err.Error(), "invalid proto file") {
				t.Fatalf("GenerateProto() error = %v, want invalid file error", err)
			}
			if strings.Contains(err.Error(), "missing protobuf tools") {
				t.Fatalf("GenerateProto() checked tools before validating files: %v", err)
			}
		})
	}
}

func TestProtoFilesInTheOldPlaceAskToBeMoved(t *testing.T) {
	want := "proto file " + filepath.Join("proto", "user.proto") + " is in the place older versions of fw used: move it to " +
		filepath.Join("proto", "user", "v1", "user.proto")
	t.Run("regenerate", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("PATH", t.TempDir())
		writeFixture(t, filepath.Join("proto", "user.proto"), `syntax = "proto3";`)
		writeFixture(t, filepath.Join("proto", "order", "v1", "order.proto"), `syntax = "proto3";`)

		err := GenerateProto(io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("GenerateProto() error = %v, want %q", err, want)
		}
	})
	t.Run("scaffold", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("PATH", t.TempDir())
		if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join("proto", "user.proto"), `syntax = "proto3";`)

		err := NewProto(io.Discard, "user", "example.com/app")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("NewProto() error = %v, want %q", err, want)
		}
		if _, err := os.Lstat(filepath.Join("proto", "user")); !os.IsNotExist(err) {
			t.Fatalf("new proto directory created; stat error = %v", err)
		}
	})
}

func TestProtoTemplateUsesModulePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "user.proto")
	data := protoData{names: names{Package: "user", Pascal: "User", Kebab: "user"}, ModulePath: "example.com/app"}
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
	if err := GenerateProto(io.Discard); err != nil {
		t.Fatalf("GenerateProto() error = %v", err)
	}
	if _, err := os.Stat(generated); err != nil {
		t.Fatalf("regenerating did not recreate %s: %v", generated, err)
	}
}
