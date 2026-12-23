package generator

import (
	"bytes"
	"errors"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestModulesFileContentIsFormatted(t *testing.T) {
	formatted, err := format.Source([]byte(modulesFileContent))
	if err != nil {
		t.Fatal(err)
	}
	if string(formatted) != modulesFileContent {
		t.Fatalf("modules.go template isn't gofmt-formatted:\n%s", modulesFileContent)
	}
}

func TestNewModuleAddsItselfToTheModulesFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, modulesFileContent)
	if err := os.Chmod(modulesFile, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"order-item", "category"} {
		var output bytes.Buffer
		if err := NewModule(&output, name, "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
			t.Fatalf("NewModule(%q) error = %v", name, err)
		}
		if !strings.Contains(output.String(), "  update internal/modules/modules.go\n") {
			t.Errorf("NewModule(%q) output doesn't report the update:\n%s", name, output.String())
		}
		if strings.Contains(output.String(), "import") {
			t.Errorf("NewModule(%q) output asks for wiring by hand:\n%s", name, output.String())
		}
	}

	content, err := os.ReadFile(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	want := `// Package modules lists the application's modules.
package modules

import (
	"github.com/charlesonunze/fw"

	"example.com/app/internal/modules/category"
	"example.com/app/internal/modules/orderitem"
)

// All returns the modules that cmd/main.go registers. fw gen module adds each
// new module to the list.
func All() []fw.Module {
	return []fw.Module{
		orderitem.New(),
		category.New(),
	}
}
`
	if string(content) != want {
		t.Fatalf("modules.go =\n%s\nwant\n%s", content, want)
	}
	info, err := os.Stat(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("modules.go permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestNewModuleLeavesAModulesFileThatListsIt(t *testing.T) {
	const content = `package modules

import (
	"github.com/charlesonunze/fw"

	"example.com/app/internal/modules/user"
)

func All() []fw.Module { return []fw.Module{user.New()} }
`
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, content)

	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if strings.Contains(output.String(), "modules.go") {
		t.Errorf("output mentions the modules file, which needs no change:\n%s", output.String())
	}
	if got, err := os.ReadFile(modulesFile); err != nil || string(got) != content {
		t.Fatalf("modules.go changed to %q (error %v)", got, err)
	}
}

func TestAddToModulesFileKeepsTheRestOfTheFile(t *testing.T) {
	const importPath = "example.com/app/internal/modules/orderitem"
	tests := []struct {
		name        string
		content     string
		wantImports []string
		wantList    []string
		wantKept    []string
	}{
		{
			name: "edited by the user",
			content: `// Package modules is ours now.
package modules

import (
	"os"

	"github.com/charlesonunze/fw"

	"example.com/app/internal/modules/payment"
)

// All returns our modules.
func All() []fw.Module {
	return []fw.Module{
		payment.New(os.Getenv("PAYMENT_KEY")), // keys come from the environment
	}
}
`,
			wantImports: []string{"os", fwImportPath, importPath, "example.com/app/internal/modules/payment"},
			wantList:    []string{`payment.New(os.Getenv("PAYMENT_KEY"))`, "orderitem.New()"},
			wantKept: []string{
				"// Package modules is ours now.",
				"// All returns our modules.",
				`payment.New(os.Getenv("PAYMENT_KEY")), // keys come from the environment` + "\n",
			},
		},
		{
			name: "one line without a trailing comma",
			content: `package modules

import "github.com/charlesonunze/fw"

import "example.com/app/internal/modules/payment"

func All() []fw.Module { return []fw.Module{payment.New()} }
`,
			wantImports: []string{fwImportPath, importPath, "example.com/app/internal/modules/payment"},
			wantList:    []string{"payment.New()", "orderitem.New()"},
			wantKept:    []string{"[]fw.Module{\n\t\tpayment.New(),\n\t\torderitem.New(),\n\t}"},
		},
		{
			name: "one line with a trailing comma",
			content: `package modules

import "github.com/charlesonunze/fw"

func All() []fw.Module { return []fw.Module{payment.New(),} }
`,
			wantImports: []string{fwImportPath, importPath},
			wantList:    []string{"payment.New()", "orderitem.New()"},
		},
		{
			name: "an empty list on one line",
			content: `package modules

import "github.com/charlesonunze/fw"

func All() []fw.Module { return []fw.Module{} }
`,
			wantImports: []string{fwImportPath, importPath},
			wantList:    []string{"orderitem.New()"},
		},
		{
			name: "fw under another name, and the list in a variable",
			content: `package modules

import (
	framework "github.com/charlesonunze/fw"
)

func All() []framework.Module {
	list := []framework.Module{
		/* first */ payment.New(),
	}
	return list
}
`,
			wantImports: []string{fwImportPath, importPath},
			wantList:    []string{"payment.New()", "orderitem.New()"},
			wantKept:    []string{"/* first */"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updated, err := addToModulesFile([]byte(tt.content), importPath, "orderitem")
			if err != nil {
				t.Fatalf("addToModulesFile() error = %v", err)
			}
			imports, list := readModulesList(t, updated)
			if !equalUnordered(imports, tt.wantImports) {
				t.Errorf("imports = %q, want %q", imports, tt.wantImports)
			}
			if strings.Join(list, "|") != strings.Join(tt.wantList, "|") {
				t.Errorf("list = %q, want %q", list, tt.wantList)
			}
			for _, kept := range tt.wantKept {
				if !strings.Contains(string(updated), kept) {
					t.Errorf("updated file lost %q:\n%s", kept, updated)
				}
			}
		})
	}
}

func TestAddToModulesFileSaysWhyItCant(t *testing.T) {
	const importPath = "example.com/app/internal/modules/orderitem"
	tests := []struct {
		name, content, want string
	}{
		{
			name:    "no list",
			content: "package modules\n\nimport \"github.com/charlesonunze/fw\"\n\nfunc All() []fw.Module { return nil }\n",
			want:    "its function All doesn't build exactly one []fw.Module list",
		},
		{
			name: "two lists",
			content: "package modules\n\nimport \"github.com/charlesonunze/fw\"\n\n" +
				"func All() []fw.Module {\n\tif debug {\n\t\treturn []fw.Module{}\n\t}\n\treturn []fw.Module{}\n}\n",
			want: "its function All doesn't build exactly one []fw.Module list",
		},
		{
			name:    "no fw import",
			content: "package modules\n\nfunc All() []any { return []any{} }\n",
			want:    "it doesn't import github.com/charlesonunze/fw",
		},
		{
			name:    "invalid Go",
			content: "package modules\n\nfunc All( {\n",
			want:    "it doesn't parse",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := addToModulesFile([]byte(tt.content), importPath, "orderitem")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("addToModulesFile() error = %v, want %q", err, tt.want)
			}
		})
	}

	t.Run("already imported", func(t *testing.T) {
		content := "package modules\n\nimport (\n\t\"github.com/charlesonunze/fw\"\n\t\"" + importPath + "\"\n)\n\n" +
			"func All() []fw.Module { return []fw.Module{orderitem.New()} }\n"
		if _, err := addToModulesFile([]byte(content), importPath, "orderitem"); !errors.Is(err, errAlreadyImported) {
			t.Fatalf("addToModulesFile() error = %v, want errAlreadyImported", err)
		}
	})
}

func TestNewModuleExplainsAModulesFileItCantUpdate(t *testing.T) {
	const content = "package modules\n\nimport \"github.com/charlesonunze/fw\"\n\nfunc All() []fw.Module { return nil }\n"
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, content)

	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	for _, want := range []string{
		"fw couldn't add it to internal/modules/modules.go, because its function All doesn't build exactly one []fw.Module list. Add it by hand:",
		`  import "example.com/app/internal/modules/user"`,
		"  user.New(),",
	} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output is missing %q:\n%s", want, output.String())
		}
	}
	if got, err := os.ReadFile(modulesFile); err != nil || string(got) != content {
		t.Fatalf("modules.go changed to %q (error %v)", got, err)
	}
}

func TestNewModuleDoesntWriteThroughASymlinkedModulesFile(t *testing.T) {
	target := filepath.Join(t.TempDir(), "modules.go")
	writeFixture(t, target, modulesFileContent)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(modulesFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, modulesFile); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if !strings.Contains(output.String(), "because it isn't a regular file") {
		t.Errorf("output doesn't explain the symlink:\n%s", output.String())
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != modulesFileContent {
		t.Fatalf("symlink target changed to %q (error %v)", got, err)
	}
}

func TestNewModuleWithoutAModulesFileAsksForMainWiring(t *testing.T) {
	t.Chdir(t.TempDir())
	var output bytes.Buffer
	if err := NewModule(&output, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if !strings.Contains(output.String(), "Don't forget to register it in cmd/main.go") {
		t.Errorf("output doesn't ask for wiring in cmd/main.go:\n%s", output.String())
	}
	if _, err := os.Lstat(modulesFile); !os.IsNotExist(err) {
		t.Fatalf("NewModule() created %s in a project without one; stat error = %v", modulesFile, err)
	}
}

func TestModuleNamesAreCheckedAgainstTheModulesFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, strings.Replace(modulesFileContent,
		"import (\n", "import (\n\t\"os\"\n\n", 1))

	// cmd/main.go doesn't import modules, so names it uses are free.
	for _, name := range []string{"log", "app"} {
		if err := NewModule(io.Discard, name, "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
			t.Errorf("NewModule(%q) error = %v", name, err)
		}
	}
	for _, name := range []string{"fw", "os"} {
		err := NewModule(io.Discard, name, "example.com/app", ModuleConfig{Router: routerChi})
		want := "internal/modules/modules.go already uses the name " + name
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("NewModule(%q) error = %v, want %q", name, err, want)
		}
	}
}

func TestModuleAndServiceCanShareANameWithAModulesFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, modulesFile, modulesFileContent)
	if err := NewModule(io.Discard, "order-item", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if err := NewService(io.Discard, "order-item", "example.com/app"); err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
}

// readModulesList returns a modules file's import paths and the source of
// each element of the list in All.
func readModulesList(t *testing.T, content []byte) (imports, list []string) {
	t.Helper()
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, "modules.go", content, parser.ParseComments)
	if err != nil {
		t.Fatalf("updated modules file doesn't parse: %v\n%s", err, content)
	}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		imports = append(imports, path)
	}
	fwName := "fw"
	for _, spec := range file.Imports {
		if spec.Path.Value == strconv.Quote(fwImportPath) && spec.Name != nil {
			fwName = spec.Name.Name
		}
	}
	lists, err := moduleList(file, fwName)
	if err != nil {
		t.Fatalf("updated modules file has no list: %v\n%s", err, content)
	}
	offset := fileSet.File(file.Pos()).Offset
	for _, element := range lists.Elts {
		list = append(list, string(content[offset(element.Pos()):offset(element.End())]))
	}
	return imports, list
}

func equalUnordered(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		seen[s]--
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}
