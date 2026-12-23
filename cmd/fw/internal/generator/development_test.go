package generator

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func assertDevelopmentFiles(t *testing.T, output string) {
	t.Helper()

	airPath := filepath.Join(output, AirConfigFile)
	airConfig, err := os.ReadFile(airPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", airPath, err)
	}
	if !strings.Contains(string(airConfig), `entrypoint = ["./tmp/main"]`) {
		t.Errorf("generated Air configuration has no application entrypoint:\n%s", airConfig)
	}

	gitignorePath := filepath.Join(output, ".gitignore")
	gitignore, err := os.ReadFile(gitignorePath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", gitignorePath, err)
	}
	if !strings.Contains(string(gitignore), "/tmp/") {
		t.Errorf("generated .gitignore does not exclude Air output:\n%s", gitignore)
	}
}

func TestEnsureAirConfigCreatesCurrentConfig(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := EnsureAirConfig(&out, dir); err != nil {
		t.Fatalf("EnsureAirConfig() error = %v", err)
	}
	if want := "  create .air.toml\n"; out.String() != want {
		t.Errorf("EnsureAirConfig() printed %q, want %q", out.String(), want)
	}

	content, err := os.ReadFile(filepath.Join(dir, AirConfigFile))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	config := string(content)
	for _, want := range []string{
		`cmd = "go build -o ./tmp/main ./cmd"`,
		`entrypoint = ["./tmp/main"]`,
		`[build.windows]`,
		`clean_on_exit = true`,
		// Long enough for fw's 30-second shutdown budget.
		`kill_delay = "35s"`,
		`send_interrupt = true`,
	} {
		if !strings.Contains(config, want) {
			t.Errorf("generated Air configuration missing %q:\n%s", want, config)
		}
	}
	if strings.Contains(config, "\n  bin =") {
		t.Errorf("generated Air configuration uses deprecated build.bin:\n%s", config)
	}
}

func TestEnsureAirConfigPreservesExistingConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, AirConfigFile)
	const existing = "custom = true\n"
	writeFixture(t, path, existing)

	var out bytes.Buffer
	if err := EnsureAirConfig(&out, dir); err != nil {
		t.Fatalf("EnsureAirConfig() error = %v", err)
	}
	if out.Len() > 0 {
		t.Errorf("EnsureAirConfig() printed %q, want nothing", out.String())
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(content) != existing {
		t.Errorf("existing configuration changed: got %q, want %q", content, existing)
	}
}

func TestEnsureAirConfigCreatesAtMostOnceConcurrently(t *testing.T) {
	dir := t.TempDir()
	outputs := make([]bytes.Buffer, 16)
	errs := make([]error, len(outputs))

	var group sync.WaitGroup
	for i := range outputs {
		group.Go(func() { errs[i] = EnsureAirConfig(&outputs[i], dir) })
	}
	group.Wait()

	created := 0
	for i := range outputs {
		if errs[i] != nil {
			t.Errorf("EnsureAirConfig() concurrent error = %v", errs[i])
		}
		if outputs[i].Len() > 0 {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("EnsureAirConfig() created the file %d times, want once", created)
	}
}
