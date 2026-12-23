package generator

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectModulePathUsesGoModSyntax(t *testing.T) {
	dir := t.TempDir()
	// A later Go release can add directives that fw doesn't know.
	writeFixture(t, filepath.Join(dir, "go.mod"), "module example.com/acme/app\n\ngo 1.25\n\nnewer directive\n")

	got, err := DetectModulePath(dir)
	if err != nil {
		t.Fatalf("DetectModulePath() error = %v", err)
	}
	if got != "example.com/acme/app" {
		t.Fatalf("DetectModulePath() = %q, want example.com/acme/app", got)
	}
}

func TestDetectModulePathRejectsUnsafePath(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, filepath.Join(dir, "go.mod"), "module example.com/acme/../app\n")

	_, err := DetectModulePath(dir)
	if err == nil || !strings.Contains(err.Error(), "invalid Go module path") {
		t.Fatalf("DetectModulePath() error = %v, want invalid module path error", err)
	}
}
