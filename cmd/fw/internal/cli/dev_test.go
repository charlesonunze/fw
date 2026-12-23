package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fakeAir puts an air on PATH that records its arguments, one per line, and
// returns the file it records them in.
func fakeAir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake air is a shell script")
	}
	bin, record := t.TempDir(), filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + record + "\n"
	if err := os.WriteFile(filepath.Join(bin, "air"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return record
}

func TestDevPassesArgumentsAfterDashToTheApp(t *testing.T) {
	record := fakeAir(t)
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n")
	for _, tt := range []struct {
		args, want []string
		printed    string
	}{
		{[]string{"dev"}, []string{"-c", ".air.toml"}, "  create .air.toml\n"},
		// Without the --, Air would take -port for one of its own flags.
		{[]string{"dev", "--", "-port", "9000"}, []string{"-c", ".air.toml", "--", "-port", "9000"}, ""},
	} {
		cmd := newRootCommand()
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(tt.args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("fw %s: %v", strings.Join(tt.args, " "), err)
		}
		recorded, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Fields(string(recorded)); !slices.Equal(got, tt.want) {
			t.Errorf("fw %s ran air %q, want %q", strings.Join(tt.args, " "), got, tt.want)
		}
		if stdout.String() != tt.printed {
			t.Errorf("fw %s printed %q, want %q", strings.Join(tt.args, " "), stdout.String(), tt.printed)
		}
	}
}
