package generator

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCreateFilesRefusesToOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "generated.go")
	writeFixture(t, path, "original")

	var out bytes.Buffer
	err := createFiles(&out, dir, renderedFile{path: "generated.go", content: []byte("replacement")})
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("createFiles() error = %v, want os.ErrExist", err)
	}
	if out.Len() > 0 {
		t.Errorf("createFiles() printed %q for a file it didn't create", out.String())
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", path, err)
	}
	if string(content) != "original" {
		t.Fatalf("existing file content = %q, want original", content)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "modules.go")
	writeFixture(t, path, "original")

	if err := writeFileAtomic(path, []byte("replacement"), 0o640); err != nil {
		t.Fatalf("writeFileAtomic() error = %v", err)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "replacement" {
		t.Errorf("content = %q, want replacement", content)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 && runtime.GOOS != "windows" {
		t.Errorf("mode = %v, %v; want 0640", info.Mode(), err)
	}

	// A file can't replace a directory.
	if err := os.Mkdir(filepath.Join(dir, "taken"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(dir, "taken"), nil, 0o644); err == nil {
		t.Fatal("writeFileAtomic() replaced a directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("a failed write left %v, want only modules.go and taken", entries)
	}
}

func TestCheckAbsent(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "file", "")
	taken := errors.New("taken")
	if err := checkAbsent("nothing", taken); err != nil {
		t.Errorf("checkAbsent(nothing) = %v, want nil", err)
	}
	if err := checkAbsent("file", taken); err != taken {
		t.Errorf("checkAbsent(file) = %v, want %v", err, taken)
	}
	if err := checkAbsent(strings.Repeat("a", 5000), taken); err == nil || err == taken {
		t.Errorf("checkAbsent(a name that's too long) = %v, want the reason", err)
	}
	if err := os.Symlink("nothing", "link"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := checkAbsent("link", taken); err != taken {
		t.Errorf("checkAbsent(a broken symlink) = %v, want %v", err, taken)
	}
}
