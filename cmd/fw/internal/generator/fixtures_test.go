package generator

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// startProject moves the test into a new project, example.com/app, that has
// the given modules, for chi.
func startProject(t *testing.T, modules ...string) {
	t.Helper()
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	for _, name := range modules {
		addModule(t, name, ModuleConfig{Router: routerChi})
	}
}

// addModule generates a module in example.com/app.
func addModule(t *testing.T, name string, cfg ModuleConfig) {
	t.Helper()
	if err := NewModule(io.Discard, name, "example.com/app", cfg); err != nil {
		t.Fatalf("NewModule(%q) error = %v", name, err)
	}
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", path, err)
	}
}

// writeTemplateFixture writes a file made from a template to path.
func writeTemplateFixture(t *testing.T, path, tmpl string, data any) {
	t.Helper()
	file, err := render(path, tmpl, data)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, string(file.content))
}

// snapshotFiles returns every path under the working directory with its
// content.
func snapshotFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(".", func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			files[path+"/"] = ""
			return err
		}
		content, err := os.ReadFile(path)
		files[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
