package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/charlesonunze/fw/cmd/fw/internal/generator"

	"github.com/spf13/cobra"
)

func TestVersionCommandAndFlag(t *testing.T) {
	want := "fw " + generator.CLIVersion() + "\n"
	for _, args := range [][]string{{"version"}, {"--version"}} {
		cmd := newRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("fw %s error = %v", strings.Join(args, " "), err)
		}
		if out.String() != want {
			t.Errorf("fw %s printed %q, want %q", strings.Join(args, " "), out.String(), want)
		}
	}
}

func TestShortForms(t *testing.T) {
	for typed, want := range map[string]string{
		"new":      "fw new",
		"n":        "fw new",
		"-n":       "fw new",
		"gen":      "fw gen",
		"generate": "fw gen",
		"g":        "fw gen",
		"-g":       "fw gen",
		"dec":      "fw dec",
		"decouple": "fw dec",
		"d":        "fw dec",
		"-d":       "fw dec",

		"gen module":         "fw gen module",
		"gen mod":            "fw gen module",
		"-g m":               "fw gen module",
		"gen service":        "fw gen service",
		"gen svc":            "fw gen service",
		"-g s":               "fw gen service",
		"generate transport": "fw gen transport",
		"-g t":               "fw gen transport",
		"generate proto":     "fw gen proto",
		"-g p":               "fw gen proto",
	} {
		root := newRootCommand()
		cmd, rest, err := root.Find(expandLetter(root, strings.Fields(typed)))
		if err != nil || cmd.CommandPath() != want || len(rest) > 0 {
			t.Errorf("fw %s finds %q with arguments %q, error %v; want %q", typed, cmd.CommandPath(), rest, err, want)
		}
	}

	// Anything else reaches Cobra as it was typed.
	for _, args := range [][]string{{}, {"-v"}, {"-h"}, {"-x"}, {"-"}, {"--gen"}, {"dev", "-g"}} {
		if got := expandLetter(newRootCommand(), args); !slices.Equal(got, args) {
			t.Errorf("expandLetter(%q) = %q, want no change", args, got)
		}
	}

	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	if err := executeCLI(t, "-g", "m", "user", "--transport", "none"); err != nil {
		t.Fatalf("fw -g m user = %v", err)
	}
	if _, err := os.Stat(filepath.Join("internal", "modules", "user", "user_module.go")); err != nil {
		t.Errorf("fw -g m user made no module: %v", err)
	}
}

// Cobra runs the first command that matches, so it wouldn't report two
// commands with the same short form.
func TestCommandNamesDontClash(t *testing.T) {
	var check func(*cobra.Command)
	check = func(parent *cobra.Command) {
		taken := map[string]string{"h": "--help", "v": "--version"}
		for _, cmd := range parent.Commands() {
			for _, name := range append([]string{cmd.Name()}, cmd.Aliases...) {
				if other := taken[name]; other != "" {
					t.Errorf("%q is both %s and %s", name, other, cmd.CommandPath())
				}
				taken[name] = cmd.CommandPath()
			}
			check(cmd)
		}
	}
	check(newRootCommand())
}

func TestCommandFlagsAreIndependent(t *testing.T) {
	tests := []struct {
		name     string
		path     []string
		flags    []string
		defaults map[string]string
	}{
		{
			name:     "new",
			path:     []string{"new"},
			flags:    []string{"--module", "example.com/first", "--router", "gin", "--local", "../fw"},
			defaults: map[string]string{"module": "", "router": "chi", "local": ""},
		},
		{
			name:     "module",
			path:     []string{"gen", "module"},
			flags:    []string{"--transport", "none", "--router", "gin"},
			defaults: map[string]string{"transport": "http", "router": ""},
		},
		{
			name:     "transport",
			path:     []string{"gen", "transport"},
			flags:    []string{"--transport", "grpc", "--router", "gin"},
			defaults: map[string]string{"transport": "", "router": ""},
		},
		{
			name:     "dec",
			path:     []string{"dec"},
			flags:    []string{"--module", "example.com/first", "--output", "standalone", "--port", ":9090", "--transport", "grpc", "--router", "gin", "--local", "../fw"},
			defaults: map[string]string{"module": "", "output": "", "port": ":8081", "transport": "http", "router": "", "local": ""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, _, err := newRootCommand().Find(tt.path)
			if err != nil {
				t.Fatal(err)
			}
			second, _, err := newRootCommand().Find(tt.path)
			if err != nil {
				t.Fatal(err)
			}
			if err := first.ParseFlags(tt.flags); err != nil {
				t.Fatal(err)
			}
			for name, want := range tt.defaults {
				got, err := second.Flags().GetString(name)
				if err != nil || got != want {
					t.Errorf("second --%s = %q, %v; want %q", name, got, err, want)
				}
				if second.Flags().Changed(name) {
					t.Errorf("second --%s marked as changed", name)
				}
			}
		})
	}
}

func TestExecuteDoesNotRetainState(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantError bool
		router    string
	}{
		{
			name:   "transport after success",
			args:   []string{"gen", "module", "first", "--transport", "none"},
			router: "chi",
		},
		{
			name:      "transport after failure",
			args:      []string{"gen", "module", "first", "--transport", "invalid"},
			wantError: true,
			router:    "chi",
		},
		{
			name:      "flags after parse failure",
			args:      []string{"gen", "module", "first", "--transport", "none", "--unknown"},
			wantError: true,
			router:    "chi",
		},
		{
			name:   "router from project metadata",
			args:   []string{"gen", "module", "first", "--router", "chi"},
			router: "gin",
		},
		{
			name:   "help",
			args:   []string{"gen", "module", "--help"},
			router: "chi",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeCLIFile(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
			writeCLIFile(t, ".fw.json", `{"router":"chi"}`)
			if err := executeCLI(t, tt.args...); (err != nil) != tt.wantError {
				t.Fatalf("first Execute() = %v, want error %v", err, tt.wantError)
			}

			writeCLIFile(t, ".fw.json", `{"router":"`+tt.router+`"}`)
			if err := executeCLI(t, "gen", "module", "user"); err != nil {
				t.Fatalf("second Execute() = %v", err)
			}
			handler, err := os.ReadFile(filepath.Join("internal", "modules", "user", "user_http.go"))
			if err != nil {
				t.Fatalf("read generated HTTP handler: %v", err)
			}
			want := "github.com/go-chi/chi/v5"
			if tt.router == "gin" {
				want = "github.com/gin-gonic/gin"
			}
			if !strings.Contains(string(handler), want) {
				t.Fatalf("HTTP handler does not import %q:\n%s", want, handler)
			}
		})
	}
}

func TestGenerateTransport(t *testing.T) {
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	writeCLIFile(t, ".fw.json", `{"router":"gin"}`)
	if err := executeCLI(t, "gen", "module", "order-item", "--transport", "none"); err != nil {
		t.Fatal(err)
	}
	if err := executeCLI(t, "gen", "transport", "order-item"); err == nil || !strings.Contains(err.Error(), `required flag(s) "transport" not set`) {
		t.Fatalf("Execute() without --transport = %v, want a required flag error", err)
	}
	if err := executeCLI(t, "gen", "transport", "order-item", "--transport", "http"); err != nil {
		t.Fatalf("Execute() = %v", err)
	}
	handler, err := os.ReadFile(filepath.Join("internal", "modules", "orderitem", "orderitem_http.go"))
	if err != nil {
		t.Fatalf("read added HTTP handler: %v", err)
	}
	if !strings.Contains(string(handler), "github.com/gin-gonic/gin") {
		t.Fatalf("added HTTP handler doesn't use the project's router:\n%s", handler)
	}
	if err := executeCLI(t, "gen", "transport", "order-item", "--transport", "http"); err == nil || !strings.Contains(err.Error(), "already has HTTP") {
		t.Fatalf("second Execute() = %v, want an existing transport error", err)
	}
}

func TestDecoupleDefaultsAfterCustomFlags(t *testing.T) {
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	writeCLIFile(t, ".fw.json", `{"router":"chi"}`)
	for _, args := range [][]string{
		{"gen", "module", "user"},
		{"dec", "user", "--module", "example.com/custom", "--output", "custom", "--port", ":9090", "--router", "chi"},
		{"dec", "user", "--module", "example.com/user-service"},
	} {
		if err := executeCLI(t, args...); err != nil {
			t.Fatalf("Execute(%v) = %v", args, err)
		}
	}
	for path, port := range map[string]string{"custom": ":9090", "microservices/user": ":8081"} {
		content, err := os.ReadFile(filepath.Join(path, "cmd", "main.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), `"`+port+`"`) {
			t.Errorf("generated main in %s does not use %s:\n%s", path, port, content)
		}
	}
}

func TestProjectPromptUsesCommandStreams(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		module    string
		wantError string
	}{
		{name: "prompt", input: "  example.com/app  \n", wantError: `unsupported router "invalid"`},
		{name: "flag", module: "example.com/app", wantError: `unsupported router "invalid"`},
		{name: "empty path", input: " \n", wantError: "module path is required"},
		{name: "read failure", wantError: "read input"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newRootCommand()
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(io.Discard)
			cmd.SetIn(strings.NewReader(tt.input))
			args := []string{"new", "app", "--router", "invalid"}
			if tt.module != "" {
				args = append(args, "--module", tt.module)
			}
			cmd.SetArgs(args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("Execute() = %v, want %q", err, tt.wantError)
			}
			if tt.name == "read failure" && !errors.Is(err, io.EOF) {
				t.Errorf("Execute() = %v, want wrapped io.EOF", err)
			}
			prompted := strings.Contains(output.String(), "Go module path (e.g. github.com/you/app): ")
			if prompted != (tt.module == "") {
				t.Errorf("prompted = %v, output = %q", prompted, output.String())
			}
		})
	}
}

func executeCLI(t *testing.T, args ...string) error {
	t.Helper()
	previous := os.Args
	defer func() { os.Args = previous }()
	os.Args = append([]string{"fw"}, args...)
	return Execute()
}

func writeCLIFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDecouplePromptsForTheModulePath(t *testing.T) {
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/acme/app\n\ngo 1.26.9\n")
	writeCLIFile(t, ".fw.json", `{"router":"chi"}`)
	if err := executeCLI(t, "gen", "module", "user"); err != nil {
		t.Fatal(err)
	}
	cmd := newRootCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	// The answer may end the input without a newline.
	cmd.SetIn(strings.NewReader("  example.com/acme/users"))
	cmd.SetArgs([]string{"dec", "user"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() = %v", err)
	}
	if want := "Go module path for the user service (e.g. example.com/acme/user-service): "; !strings.Contains(output.String(), want) {
		t.Errorf("output = %q, want the prompt %q", output.String(), want)
	}
	goMod, err := os.ReadFile(filepath.Join("microservices", "user", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(goMod), "module example.com/acme/users\n") {
		t.Errorf("go.mod = %q, want the module path from the prompt", goMod)
	}
}

func TestDecoupleChecksItsFlagsBeforeItAsks(t *testing.T) {
	t.Chdir(t.TempDir())
	writeCLIFile(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	for flag, want := range map[string]string{
		"--port=8081":      `invalid --port "8081": start it with a colon`,
		"--transport=smtp": `unsupported transport "smtp"`,
	} {
		cmd := newRootCommand()
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(io.Discard)
		cmd.SetIn(strings.NewReader("example.com/user\n"))
		cmd.SetArgs([]string{"dec", "user", flag})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("fw dec user %s = %v, want %q", flag, err, want)
		}
		if output.Len() > 0 {
			t.Errorf("fw dec user %s printed %q first", flag, output.String())
		}
	}
}

func TestUsageIsPrintedOnlyForUsageErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tt := range []struct {
		args  []string
		usage bool
	}{
		{[]string{"dev"}, false},                           // no go.mod
		{[]string{"dec", "user", "--port", "8081"}, false}, // a flag's value, checked when it runs
		{[]string{"dev", "--bogus"}, true},
		{[]string{"gen", "module"}, true},
		{[]string{"gen", "transport", "user"}, true}, // without the required --transport
	} {
		cmd := newRootCommand()
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs(tt.args)
		if err := cmd.Execute(); err == nil {
			t.Fatalf("fw %s succeeded", strings.Join(tt.args, " "))
		}
		if got := strings.Contains(output.String(), "Usage:"); got != tt.usage {
			t.Errorf("fw %s printed its usage = %v, want %v:\n%s", strings.Join(tt.args, " "), got, tt.usage, output.String())
		}
	}
}
