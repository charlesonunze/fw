package generator

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type protoData struct {
	names
	ModulePath string // e.g. "github.com/you/myapp"
}

// NewProto scaffolds a .proto file for an existing module and generates its
// Go code. The module's own code supplies its names: its package, and the
// type its Service creates.
func NewProto(w io.Writer, name, modPath string) (err error) {
	if _, err := parseName(name); err != nil {
		return err
	}
	if err := validateModulePath(modPath); err != nil {
		return err
	}
	n, err := existingModule(name)
	if err != nil {
		return err
	}
	protoFile, pbOut := protoPaths(n)
	if err := checkProtoFileAbsent(n, protoFile); err != nil {
		return err
	}
	if err := checkProtoTools(); err != nil {
		return err
	}
	proto, err := renderProto(n, protoFile, protoData{names: n, ModulePath: modPath})
	if err != nil {
		return err
	}
	if err := writeProto(w, proto, modPath); err != nil {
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
// the current place or the place older versions of fw used. A second proto
// file for the module would generate the same Go code again.
func checkProtoFileAbsent(n names, protoFile string) error {
	if err := validateLocalDirectoryPath(filepath.Dir(protoFile)); err != nil {
		return err
	}
	for _, path := range []string{protoFile, oldProtoFile(n)} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("proto file %q already exists", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect proto file %q: %w", path, err)
		}
	}
	return nil
}

// writeProto writes a rendered proto file and generates its Go code. If
// either step fails, it removes the proto file again, and the directories it
// was written into if nothing else is in them.
func writeProto(w io.Writer, proto renderedFile, modPath string) (err error) {
	fmt.Fprintf(w, "  create %s\n", proto.path)
	if err := writeFileExclusive(proto.path, proto.content, 0o644); err != nil {
		return err
	}
	defer removeProtoOnError(proto.path, &err)
	if err := runProtoc(w, modPath, []string{proto.path}); err != nil {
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

// GenerateProto generates Go code for every .proto file under proto/ whose
// go_package option is in the project's module. Each file's code goes where
// its go_package says. A file without go_package, or one whose Go code
// belongs to another module, such as a vendored google/api file, is
// skipped.
func GenerateProto(w io.Writer, modPath string) error {
	if err := validateModulePath(modPath); err != nil {
		return err
	}
	if err := validateLocalDirectoryPath("proto"); err != nil {
		return err
	}
	type target struct{ file, dir string }
	var targets []target
	err := filepath.WalkDir("proto", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(path) != ".proto" {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("refuse to generate from non-regular proto file %q", path)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read proto file %q: %w", path, err)
		}
		importPath := goPackagePath(content)
		dir, inModule := strings.CutPrefix(importPath, modPath+"/")
		switch {
		case importPath == "":
			fmt.Fprintf(w, "  skip   %s: it has no go_package option\n", path)
		case !inModule:
			fmt.Fprintf(w, "  skip   %s: its Go package %s isn't in %s\n", path, importPath, modPath)
		default:
			targets = append(targets, target{file: path, dir: dir})
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("no proto directory: run 'fw generate proto <module>' to create a proto file")
	}
	if err != nil {
		return fmt.Errorf("find proto files: %w", err)
	}
	if len(targets) == 0 {
		return fmt.Errorf("no .proto files under proto/ have a go_package in %s", modPath)
	}
	if err := checkProtoTools(); err != nil {
		return err
	}

	files := make([]string, 0, len(targets))
	for _, target := range targets {
		fmt.Fprintf(w, "  gen    %s → %s/\n", target.file, target.dir)
		files = append(files, target.file)
	}
	if err := runProtoc(w, modPath, files); err != nil {
		return fmt.Errorf("protoc failed: %w", err)
	}
	return nil
}

// goPackagePattern matches a proto file's go_package option, as
// "<import path>" or "<import path>;<package name>".
var goPackagePattern = regexp.MustCompile(`(?m)^\s*option\s+go_package\s*=\s*"([^";]*)(;[^"]*)?"\s*;`)

// goPackagePath returns the Go import path in a proto file's go_package
// option, or "" if it has none.
func goPackagePath(content []byte) string {
	match := goPackagePattern.FindSubmatch(content)
	if match == nil {
		return ""
	}
	return string(match[1])
}

// runProtoc generates the Go code for proto files under proto/. As
// protoc-gen-go's module option does, each file's code goes where its
// go_package says, relative to the project's module. protoc writes to a
// staging directory first, and fw checks every path it wrote before copying
// any of them into the project.
func runProtoc(w io.Writer, modPath string, protoFiles []string) (err error) {
	stage, err := os.MkdirTemp("", "fw-protoc-*")
	if err != nil {
		return fmt.Errorf("create protobuf staging directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(stage); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove protobuf staging directory: %w", removeErr))
		}
	}()

	// protoc names input files relative to the include path.
	args := []string{
		"--go_out=" + stage,
		"--go_opt=module=" + modPath,
		"--go-grpc_out=" + stage,
		"--go-grpc_opt=module=" + modPath,
		"-I", "proto",
	}
	for _, file := range protoFiles {
		relative, err := filepath.Rel("proto", file)
		if err != nil {
			return fmt.Errorf("locate %s under proto/: %w", file, err)
		}
		args = append(args, filepath.ToSlash(relative))
	}
	cmd := exec.Command("protoc", args...)
	cmd.Stdout = w
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run protoc: %w", err)
	}

	var generated []string
	err = filepath.WalkDir(stage, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() || filepath.Ext(relative) != ".go" {
			return fmt.Errorf("unexpected protoc output %q", relative)
		}
		if err := validateLocalDirectoryPath(filepath.Dir(relative)); err != nil {
			return fmt.Errorf("protoc output %q: %w", relative, err)
		}
		generated = append(generated, relative)
		return nil
	})
	if err != nil {
		return fmt.Errorf("read protobuf staging directory: %w", err)
	}
	if len(generated) == 0 {
		return errors.New("protoc produced no output")
	}
	for _, relative := range generated {
		content, err := os.ReadFile(filepath.Join(stage, relative))
		if err != nil {
			return fmt.Errorf("read generated protobuf file %s: %w", relative, err)
		}
		if err := writeFileAtomic(relative, content, 0o644); err != nil {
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

var protoFileTmpl = `syntax = "proto3";

package {{ .Package }}.v1;

option go_package = "{{ .ModulePath }}/internal/modules/{{ .Dir }}/pb;{{ .Package }}pb";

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
