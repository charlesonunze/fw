package generator

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type protoData struct {
	names
	ModulePath string // e.g. "github.com/you/myapp"
}

// NewProto scaffolds a .proto file for an existing module and generates its
// Go code. The module's const Name supplies the words of its type names.
func NewProto(w io.Writer, name, modPath string) (err error) {
	n, err := parseName(name)
	if err != nil {
		return err
	}
	if err := validateModulePath(modPath); err != nil {
		return err
	}

	protoFile, pbOut := protoPaths(n)
	if err := checkProtoFileAbsent(n, protoFile); err != nil {
		return err
	}
	n, err = moduleNames(name)
	if err != nil {
		return err
	}
	if err := checkProtoTools(); err != nil {
		return err
	}
	proto, err := renderProto(n, protoFile, protoData{names: n, ModulePath: modPath})
	if err != nil {
		return err
	}
	if err := writeProto(w, proto, pbOut); err != nil {
		return err
	}

	fmt.Fprintf(w, "\nProto file created at %s\n", protoFile)
	fmt.Fprintf(w, "Generated Go code will be at %s/\n", pbOut)
	return nil
}

// protoPaths returns where a module's proto file and its Go code go. The
// proto file follows buf's layout: package orderitem.v1 lives in
// proto/orderitem/v1/orderitem.proto. The Go code stays in the module.
func protoPaths(n names) (protoFile, pbOut string) {
	return filepath.Join("proto", n.Package, "v1", n.Package+".proto"), filepath.Join(moduleDir(n), "pb")
}

// oldProtoFile returns where fw v0.5 put a module's proto file.
func oldProtoFile(n names) string {
	return filepath.Join("proto", n.Package+".proto")
}

// renderProto renders a module's proto file after checking that it doesn't
// exist yet.
func renderProto(n names, protoFile string, data protoData) (renderedFile, error) {
	if err := checkProtoFileAbsent(n, protoFile); err != nil {
		return renderedFile{}, err
	}
	return render(protoFile, protoFileTmpl, data)
}

// checkProtoFileAbsent refuses a module whose proto file exists, in either
// the current place or the place older versions of fw used.
func checkProtoFileAbsent(n names, protoFile string) error {
	if err := validateLocalDirectoryPath(filepath.Dir(protoFile)); err != nil {
		return err
	}
	for _, path := range []string{protoFile, oldProtoFile(n)} {
		_, err := os.Lstat(path)
		switch {
		case err == nil && path == protoFile:
			return fmt.Errorf("proto file %q already exists", protoFile)
		case err == nil:
			return oldProtoError(path)
		case !errors.Is(err, os.ErrNotExist):
			return fmt.Errorf("inspect proto file %q: %w", path, err)
		}
	}
	return nil
}

// oldProtoError asks for a proto file from an older fw to be moved to buf's
// layout.
func oldProtoError(path string) error {
	stem := stripExt(filepath.Base(path))
	if n, err := parseName(stem); err == nil {
		return fmt.Errorf(
			"proto file %s is in the place older versions of fw used: move it to %s, where buf expects package %s.v1",
			path, filepath.Join("proto", n.Package, "v1", n.Package+".proto"), n.Package,
		)
	}
	return fmt.Errorf("proto file %s is in the place older versions of fw used: move it to proto/<package>/v1/<package>.proto", path)
}

// writeProto writes a rendered proto file and generates its Go code. If
// either step fails, it removes the proto file again, and the directories it
// was written into if nothing else is in them.
func writeProto(w io.Writer, proto renderedFile, pbOut string) (err error) {
	fmt.Fprintf(w, "  create %s\n", proto.path)
	if err := writeFileExclusive(proto.path, proto.content, 0o644); err != nil {
		return err
	}
	defer removeProtoOnError(proto.path, &err)
	if err := runProtoc(w, proto.path, pbOut); err != nil {
		return fmt.Errorf("generate Go code from %s: %w", proto.path, err)
	}
	return nil
}

// removeProtoOnError removes a proto file that fw wrote if *result is an
// error, and the directories it was written into if nothing else is in them.
func removeProtoOnError(path string, result *error) {
	if *result == nil {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		*result = errors.Join(*result, fmt.Errorf("remove incomplete proto file %s: %w", path, err))
		return
	}
	versionDir := filepath.Dir(path)
	_ = os.Remove(versionDir)
	_ = os.Remove(filepath.Dir(versionDir))
}

// GenerateProto runs protoc on every proto/<package>/v1/<package>.proto.
func GenerateProto(w io.Writer) error {
	if err := validateLocalDirectoryPath("proto"); err != nil {
		return err
	}
	old, err := filepath.Glob(filepath.Join("proto", "*.proto"))
	if err != nil {
		return fmt.Errorf("find proto files: %w", err)
	}
	if len(old) > 0 {
		return oldProtoError(old[0])
	}
	files, err := filepath.Glob(filepath.Join("proto", "*", "v1", "*.proto"))
	if err != nil {
		return fmt.Errorf("find proto files: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("no .proto files found under proto/*/v1/")
	}
	type target struct {
		file string
		name string
	}
	targets := make([]target, 0, len(files))
	for _, file := range files {
		info, err := os.Lstat(file)
		if err != nil {
			return fmt.Errorf("inspect proto file %q: %w", file, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refuse to generate from non-regular proto file %q", file)
		}
		name := stripExt(filepath.Base(file))
		directory := filepath.Base(filepath.Dir(filepath.Dir(file)))
		if !isPackageName(name) || directory != name {
			return fmt.Errorf("invalid proto file %q: name it after its module's package, such as proto/orderitem/v1/orderitem.proto", file)
		}
		if err := validateLocalDirectoryPath(filepath.Dir(file)); err != nil {
			return err
		}
		if err := validateLocalDirectoryPath(filepath.Join("internal", "modules", name, "pb")); err != nil {
			return err
		}
		targets = append(targets, target{file: file, name: name})
	}
	if err := checkProtoTools(); err != nil {
		return err
	}

	for _, target := range targets {
		pbOut := filepath.Join("internal", "modules", target.name, "pb")
		fmt.Fprintf(w, "  gen    %s → %s/\n", target.file, pbOut)
		if err := runProtoc(w, target.file, pbOut); err != nil {
			return fmt.Errorf("protoc failed for %s: %w", target.file, err)
		}
	}
	return nil
}

func runProtoc(w io.Writer, protoFile, pbOut string) (err error) {
	if err := validateLocalDirectoryPath(pbOut); err != nil {
		return err
	}
	if info, statErr := os.Lstat(pbOut); statErr == nil && !info.IsDir() {
		return fmt.Errorf("protobuf output path %s is not a directory", pbOut)
	} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("inspect protobuf output path %s: %w", pbOut, statErr)
	}
	stage, err := os.MkdirTemp("", "fw-protoc-*")
	if err != nil {
		return fmt.Errorf("create protobuf staging directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(stage); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove protobuf staging directory: %w", removeErr))
		}
	}()

	// protoc names files relative to the include path, so the Go code for
	// proto/orderitem/v1/orderitem.proto lands in <stage>/orderitem/v1.
	relative, err := filepath.Rel("proto", protoFile)
	if err != nil {
		return fmt.Errorf("locate %s under proto/: %w", protoFile, err)
	}
	cmd := exec.Command("protoc",
		"--go_out="+stage,
		"--go_opt=paths=source_relative",
		"--go-grpc_out="+stage,
		"--go-grpc_opt=paths=source_relative",
		"-I", "proto",
		filepath.ToSlash(relative),
	)
	cmd.Stdout = w
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run protoc: %w", err)
	}

	generated := filepath.Join(stage, filepath.Dir(relative))
	entries, err := os.ReadDir(generated)
	if errors.Is(err, os.ErrNotExist) || err == nil && len(entries) == 0 {
		return errors.New("protoc produced no output")
	}
	if err != nil {
		return fmt.Errorf("read protobuf staging directory: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected protoc output %q", entry.Name())
		}
		content, err := os.ReadFile(filepath.Join(generated, entry.Name()))
		if err != nil {
			return fmt.Errorf("read generated protobuf file %s: %w", entry.Name(), err)
		}
		if err := writeFileAtomic(filepath.Join(pbOut, entry.Name()), content, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func checkProtoTools() error {
	tools := []string{"protoc", "protoc-gen-go", "protoc-gen-go-grpc"}
	var missing []string
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf(
			"missing protobuf tools: %s; install protoc and run 'go install google.golang.org/protobuf/cmd/protoc-gen-go@latest' and 'go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest'",
			strings.Join(missing, ", "),
		)
	}
	return nil
}

func stripExt(filename string) string {
	ext := filepath.Ext(filename)
	return filename[:len(filename)-len(ext)]
}

var protoFileTmpl = `syntax = "proto3";

package {{ .Package }}.v1;

option go_package = "{{ .ModulePath }}/internal/modules/{{ .Package }}/pb;{{ .Package }}pb";

// {{ .Pascal }}Service manages {{ .Kebab }} records.
service {{ .Pascal }}Service {
  rpc Create{{ .Pascal }}(Create{{ .Pascal }}Request) returns (Create{{ .Pascal }}Response);
  rpc Get{{ .Pascal }}(Get{{ .Pascal }}Request) returns (Get{{ .Pascal }}Response);
}

// Create{{ .Pascal }}Request holds the fields of a new {{ .Kebab }}.
message Create{{ .Pascal }}Request {}

message Create{{ .Pascal }}Response {
  string id = 1;
}

message Get{{ .Pascal }}Request {
  string id = 1;
}

message Get{{ .Pascal }}Response {
  string id = 1;
}
`
