package generator

import (
	"errors"
	"fmt"
	"go/version"
	"os"
	"path/filepath"

	"golang.org/x/mod/modfile"
)

// readGoMod parses the go.mod file at path.
func readGoMod(path string) (*modfile.File, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	file, err := modfile.Parse(path, content, nil)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return file, nil
}

// DetectModulePath returns the module path of the project in dir. It needs
// only the module line of go.mod, so a directive that is newer than fw
// doesn't stop fw from generating code.
func DetectModulePath(dir string) (string, error) {
	content, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	path := modfile.ModulePath(content)
	if path == "" {
		return "", errors.New("module directive not found in go.mod")
	}
	if err := validateModulePath(path); err != nil {
		return "", err
	}
	return path, nil
}

// readGoVersion returns the Go version that the go.mod file at path names.
func readGoVersion(path string) (string, error) {
	file, err := readGoMod(path)
	if err != nil {
		return "", err
	}
	if file.Go == nil {
		return "", fmt.Errorf("go directive not found in %s", path)
	}
	if !version.IsValid("go" + file.Go.Version) {
		return "", fmt.Errorf("invalid Go version %q in %s", file.Go.Version, path)
	}
	return file.Go.Version, nil
}

// newGoMod returns a go.mod file that requires nothing yet.
func newGoMod(modulePath, goVersion string) *projectFile {
	return &projectFile{path: "go.mod", content: fmt.Appendf(nil, "module %s\n\ngo %s\n", modulePath, goVersion)}
}
