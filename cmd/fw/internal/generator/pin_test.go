package generator

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
)

func TestPinnedVersion(t *testing.T) {
	for version, want := range map[string]string{
		"v0.6.0":                               "v0.6.0",
		"v1.2.3":                               "v1.2.3",
		"v0.6.1-0.20261221134826-210d9d9905b6": "",
		"v0.6.1-0.20261221134826-210d9d9905b6+dirty": "",
		"v0.6.0+dirty": "",
		"v0.6.0-rc.1":  "",
		"(devel)":      "",
	} {
		setCLIVersion(t, version)
		if got := pinnedVersion(); got != want {
			t.Errorf("pinnedVersion() for CLI %s = %q, want %q", version, got, want)
		}
	}
}

func TestRequireFWPinsTheCLIsVersion(t *testing.T) {
	for router, server := range map[string]string{
		routerChi: "github.com/charlesonunze/fw/adapters/chi",
		routerGin: "github.com/charlesonunze/fw/adapters/gin",
		"":        "github.com/charlesonunze/fw/transport/grpc",
	} {
		dir := t.TempDir()
		writeGoModFixture(t, filepath.Join(dir, "go.mod"), "module example.com/app\n\ngo 1.26\n")
		setCLIVersion(t, "v0.6.0")

		var out bytes.Buffer
		if err := requireFW(&out, dir, router, ""); err != nil {
			t.Fatalf("requireFW(%q) error = %v", router, err)
		}
		want := map[string]string{"github.com/charlesonunze/fw": "v0.6.0", server: "v0.6.0"}
		if got := requirements(t, filepath.Join(dir, "go.mod")); !maps.Equal(got, want) {
			t.Errorf("requireFW(%q) made go.mod require %v, want %v", router, got, want)
		}
		if want := "  edit   go mod (fw v0.6.0)\n"; out.String() != want {
			t.Errorf("requireFW(%q) printed %q, want %q", router, out.String(), want)
		}
	}
}

func TestPinFWModulesLeavesADevelopmentBuildToTidy(t *testing.T) {
	dir := t.TempDir()
	const goMod = "module example.com/app\n\ngo 1.26\n"
	writeGoModFixture(t, filepath.Join(dir, "go.mod"), goMod)
	setCLIVersion(t, "v0.0.0-20261221164805-57acb74f1e7e+dirty")

	var out bytes.Buffer
	if err := pinFWModules(&out, dir, fwImportPath); err != nil {
		t.Fatalf("pinFWModules() error = %v", err)
	}
	if content, _ := os.ReadFile(filepath.Join(dir, "go.mod")); string(content) != goMod {
		t.Errorf("a development build changed go.mod:\n%s", content)
	}
	if want := "development build (v0.0.0-20261221164805-57acb74f1e7e+dirty)"; !strings.Contains(out.String(), want) {
		t.Errorf("pinFWModules() printed %q, want it to mention %q", out.String(), want)
	}
}

func TestRequireGRPCTransportPinsItOnce(t *testing.T) {
	const head = "module example.com/app\n\ngo 1.26\n\nrequire github.com/charlesonunze/fw v0.6.0\n"
	tests := []struct {
		name    string
		goMod   string
		want    string // the transport's required version, if go.mod changes
		printed string
	}{
		{name: "a project without it", goMod: head, want: "v0.6.0", printed: "  edit   go mod (fw v0.6.0)"},
		{name: "a project that requires it", goMod: head + "\nrequire github.com/charlesonunze/fw/transport/grpc v0.6.2\n"},
		{name: "a local fw", goMod: head + "\nreplace github.com/charlesonunze/fw => ../fw\n"},
		{name: "a local transport", goMod: head + "\nreplace github.com/charlesonunze/fw/transport/grpc => ../grpc\n"},
		{name: "a go.mod that doesn't parse", goMod: "module\n", printed: "  warn   parse go.mod: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeGoModFixture(t, "go.mod", tt.goMod)
			setCLIVersion(t, "v0.6.0")

			var out bytes.Buffer
			requireGRPCTransport(&out)
			content, err := os.ReadFile("go.mod")
			if err != nil {
				t.Fatal(err)
			}
			if tt.want == "" && string(content) != tt.goMod {
				t.Errorf("go.mod changed to:\n%s", content)
			}
			if tt.want != "" {
				if got := requirements(t, "go.mod")[grpcTransportModule]; got != tt.want {
					t.Errorf("go.mod requires the gRPC transport %q, want %q:\n%s", got, tt.want, content)
				}
			}
			if !strings.Contains(out.String(), tt.printed) || tt.printed == "" && out.Len() > 0 {
				t.Errorf("requireGRPCTransport() printed %q, want %q", out.String(), tt.printed)
			}
		})
	}
}

func writeGoModFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// requirements returns the module versions a go.mod requires.
func requirements(t *testing.T, path string) map[string]string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := modfile.Parse(path, content, nil)
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{}
	for _, require := range file.Require {
		versions[require.Mod.Path] = require.Mod.Version
	}
	return versions
}

func TestWarnAboutOtherRelease(t *testing.T) {
	const head = "module example.com/app\n\ngo 1.26\n\n"
	tests := []struct {
		name  string
		cli   string
		goMod string
		want  string
	}{
		{
			name:  "another minor version",
			cli:   "v0.7.0",
			goMod: head + "require github.com/charlesonunze/fw v0.6.2\n",
			want: "  warn   this project requires fw v0.6.2 and this CLI is v0.7.0, so the code it generates may not compile\n" +
				"         install the matching CLI: go install github.com/charlesonunze/fw/cmd/fw@v0.6.2\n",
		},
		{name: "another patch version", cli: "v0.6.0", goMod: head + "require github.com/charlesonunze/fw v0.6.3\n"},
		{name: "a local fw", cli: "v0.7.0", goMod: head + "require github.com/charlesonunze/fw v0.0.0\n\nreplace github.com/charlesonunze/fw => ../fw\n"},
		{name: "a development build", cli: "v0.7.1-0.20261221134826-210d9d9905b6", goMod: head + "require github.com/charlesonunze/fw v0.6.2\n"},
		{name: "no fw requirement", cli: "v0.7.0", goMod: head},
		{name: "no go.mod", cli: "v0.7.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.goMod != "" {
				writeGoModFixture(t, filepath.Join(dir, "go.mod"), tt.goMod)
			}
			setCLIVersion(t, tt.cli)
			var out bytes.Buffer
			WarnAboutOtherRelease(&out, dir)
			if out.String() != tt.want {
				t.Errorf("WarnAboutOtherRelease() printed %q, want %q", out.String(), tt.want)
			}
		})
	}
}
