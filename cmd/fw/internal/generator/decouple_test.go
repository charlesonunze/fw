package generator

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMainTemplateUsesSelectedTransport(t *testing.T) {
	tests := []struct {
		name, router, transport string
		want, doNotWant         []string
	}{
		{"chi", routerChi, "http", []string{"router := chi.NewRouter()", "fwhttp.New(fwrouter.NewAdapter(router), fwhttp.Config{"}, []string{"fwgrpc", "gin"}},
		{"gin", routerGin, "http", []string{"router := gin.New()", "fwhttp.New(fwrouter.NewAdapter(router), fwhttp.Config{"}, []string{"fwgrpc", "chi"}},
		{"grpc", "", "grpc", []string{"grpcTransport := fwgrpc.New(fwgrpc.Config{"}, []string{"fwrouter", "fwhttp"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := projectData{ModulePath: "example.com/user-service", Router: tt.router, Transport: tt.transport, Port: ":8081"}
			main, err := render("main.go", projectMainTmpl, data)
			if err != nil {
				t.Fatalf("render() error = %v", err)
			}
			for _, want := range slices.Concat(tt.want, []string{
				`Addr: ":8081"`,
				`"example.com/user-service/internal/modules"`,
				"app.RegisterModules(modules.All()...)",
			}) {
				if !strings.Contains(string(main.content), want) {
					t.Errorf("generated main missing %q:\n%s", want, main.content)
				}
			}
			for _, unwanted := range tt.doNotWant {
				if strings.Contains(string(main.content), unwanted) {
					t.Errorf("generated main unexpectedly contains %q:\n%s", unwanted, main.content)
				}
			}
		})
	}
}

func TestCheckServable(t *testing.T) {
	tests := []struct {
		name, source string
		want         string // part of the error, or empty for none
	}{
		{
			name: "method on the module",
			source: `type Module struct{}
func New() *Module { return &Module{} }
func (m *Module) RegisterGRPC(*grpc.Server) {}
`,
		},
		{
			name: "method on the module's value",
			source: `type Module struct{}
func New() Module { return Module{} }
func (m Module) RegisterGRPC(*grpc.Server) {}
`,
		},
		{
			name: "method on a handler that the module embeds",
			source: `type Module struct{ *handler }
type handler struct{}
func New() *Module { return &Module{&handler{}} }
func (h *handler) RegisterGRPC(*grpc.Server) {}
`,
		},
		{
			name: "function instead of a method",
			source: `type Module struct{}
func New() *Module { return &Module{} }
func RegisterGRPC(*grpc.Server) {}
`,
			want: `module "user" does not implement fwgrpc.Module: add RegisterGRPC`,
		},
		{
			name: "method with another parameter",
			source: `type Module struct{}
func New() *Module { return &Module{} }
func (m *Module) RegisterGRPC(grpc.ServiceRegistrar) {}
`,
			want: `module "user" does not implement fwgrpc.Module: add RegisterGRPC`,
		},
		{
			name: "method with another package's server",
			source: `import "example.com/rpc"
type Module struct{}
func New() *Module { return &Module{} }
func (m *Module) RegisterGRPC(*rpc.Server) {}
`,
			want: `module "user" does not implement fwgrpc.Module: add RegisterGRPC`,
		},
		{
			name: "no New",
			source: `type Module struct{}
func (m *Module) RegisterGRPC(*grpc.Server) {}
`,
			want: `module "user" needs a New function that takes no arguments and returns only the module`,
		},
		{
			name: "New with an argument",
			source: `type Module struct{}
func New(name string) *Module { return &Module{} }
func (m *Module) RegisterGRPC(*grpc.Server) {}
`,
			want: "because the new project calls user.New()",
		},
		{
			name: "New with an error",
			source: `type Module struct{}
func New() (*Module, error) { return &Module{}, nil }
func (m *Module) RegisterGRPC(*grpc.Server) {}
`,
			want: "because the new project calls user.New()",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			source := "package user\n\nimport \"google.golang.org/grpc\"\n\n" + tt.source
			writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), source)
			m, err := readModule("user")
			if err != nil {
				t.Fatalf("readModule() error = %v", err)
			}
			err = checkServable(m, "user", "grpc", "")
			if tt.want == "" && err != nil {
				t.Fatalf("checkServable() error = %v", err)
			}
			if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("checkServable() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDecoupleModuleRequiresAValidModulePath(t *testing.T) {
	for _, tt := range []struct{ modulePath, want string }{
		{"", "module path is required"},
		{"order-service", "invalid Go module path"},
		{"example.com/order-service\nreplace evil.invalid => /tmp", "invalid Go module path"},
	} {
		t.Run(tt.modulePath, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
			if err := NewModule(io.Discard, "order", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
				t.Fatalf("NewModule() error = %v", err)
			}
			err := DecoupleModule(io.Discard, "order", "example.com/app", DecoupleConfig{ModulePath: tt.modulePath, Port: ":8081", Transport: "http", Router: routerChi})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DecoupleModule() error = %v, want %q", err, tt.want)
			}
			if _, err := os.Stat(filepath.Join("microservices", "order")); !os.IsNotExist(err) {
				t.Fatalf("created output: %v", err)
			}
		})
	}
}

func TestDecoupleModuleRejectsInvalidTransport(t *testing.T) {
	err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: "output", Port: ":8080", Transport: "htttp", Router: routerChi})
	if err == nil || !strings.Contains(err.Error(), "unsupported transport") {
		t.Fatalf("DecoupleModule() error = %v, want unsupported transport error", err)
	}
}

func TestDecoupleModuleRejectsInvalidPortBeforeCreatingOutput(t *testing.T) {
	t.Chdir(t.TempDir())

	err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: "output", Port: ":8080\nEXPOSE 22", Transport: "http", Router: routerChi})
	if err == nil || !strings.Contains(err.Error(), "invalid --port") {
		t.Fatalf("DecoupleModule() error = %v, want an invalid port error", err)
	}
	if _, statErr := os.Lstat("output"); !os.IsNotExist(statErr) {
		t.Fatalf("output created for invalid port; stat error = %v", statErr)
	}
}

func TestDecoupleModuleRejectsTransportNotImplementedByModule(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.25.2\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}

	err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: "output", Port: ":9090", Transport: "grpc", Router: routerChi})
	if err == nil || !strings.Contains(err.Error(), "does not implement fwgrpc.Module") {
		t.Fatalf("DecoupleModule() error = %v, want missing fwgrpc.Module error", err)
	}
}

func TestDetectDepsSupportsFlatModules(t *testing.T) {
	t.Chdir(t.TempDir())

	writeFixture(t, filepath.Join("internal", "modules", "order", "order_service.go"), `package order

import (
	"example.com/app/internal/modules/user"
	"example.com/app/internal/modules/inventory"
	"example.com/app/internal/modules/order/pb"
)
`)
	writeFixture(t, filepath.Join("internal", "modules", "order", "nested", "nested.go"), `package nested

import "example.com/app/internal/modules/user"
`)

	got, err := readDeps("order")
	if err != nil {
		t.Fatalf("detectDeps() error = %v", err)
	}
	want := []string{"inventory", "user"}
	if !slices.Equal(got, want) {
		t.Errorf("detectDeps() = %v, want %v", got, want)
	}
}

// TestDetectDepsCountsOnlyImportsOfAModule checks that any directory name
// Go accepts works, and that importing only a module's subpackage doesn't
// make the module a dependency, which would need a stand-in.
func TestDetectDepsCountsOnlyImportsOfAModule(t *testing.T) {
	t.Chdir(t.TempDir())

	writeFixture(t, filepath.Join("internal", "modules", "order", "order_service.go"), `package order

import (
	"example.com/app/internal/modules/order_item"
	"example.com/app/internal/modules/user-profile/store"
)
`)

	got, err := readDeps("order")
	if err != nil {
		t.Fatalf("detectDeps() error = %v", err)
	}
	if want := []string{"order_item"}; !slices.Equal(got, want) {
		t.Errorf("detectDeps() = %v, want %v", got, want)
	}
}

func TestDetectDepsRejectsUnsafeModuleName(t *testing.T) {
	t.Chdir(t.TempDir())

	writeFixture(t, filepath.Join("internal", "modules", "order", "order_service.go"), `package order

import _ "example.com/app/internal/modules/../outside"
`)

	_, err := readDeps("order")
	if err == nil || !strings.Contains(err.Error(), `invalid import "example.com/app/internal/modules/../outside"`) {
		t.Fatalf("detectDeps() error = %v, want invalid import error", err)
	}
}

// readDeps returns the modules of example.com/app that module imports.
func readDeps(module string) ([]string, error) {
	files, _, err := readTree(moduleDir(module))
	if err != nil {
		return nil, err
	}
	return detectDeps(files, "example.com/app", module)
}

func TestMoveImports(t *testing.T) {
	p := decoupledProject{
		DecoupleConfig: DecoupleConfig{ModulePath: "order-service"},
		source:         "example.com/app",
		module:         names{Dir: "order"},
		standIns:       []standIn{{names: names{Dir: "user"}}},
	}
	path := filepath.Join("internal", "modules", "order", "order_grpc.go")
	for _, tt := range []struct{ name, imported, want string }{
		{"own package", "example.com/app/internal/modules/order", "order-service/internal/modules/order"},
		{"own subpackage", "example.com/app/internal/modules/order/pb", "order-service/internal/modules/order/pb"},
		{"stand-in", "example.com/app/internal/modules/user", "order-service/internal/modules/user"},
		{"stand-in's subpackage", "example.com/app/internal/modules/user/pb", "example.com/app/internal/modules/user/pb"},
		{"module without a stand-in", "example.com/app/internal/modules/ledger", "example.com/app/internal/modules/ledger"},
		{"longer name", "example.com/app/internal/modules/orders", "example.com/app/internal/modules/orders"},
		{"shared package", "example.com/app/internal/database", "example.com/app/internal/database"},
		{"other project", "example.com/other/internal/modules/order", "example.com/other/internal/modules/order"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			source := fmt.Sprintf("package order\n\nimport _ %q\n\nconst documentation = %q\n", tt.imported, tt.imported)
			file, err := parseGo(path, []byte(source))
			if err != nil {
				t.Fatal(err)
			}
			file.mode = 0o600
			moved, err := p.moveImports(file)
			if err != nil {
				t.Fatalf("moveImports() error = %v", err)
			}
			want := fmt.Sprintf("package order\n\nimport _ %q\n\nconst documentation = %q\n", tt.want, tt.imported)
			if string(moved.content) != want {
				t.Errorf("content = %s, want %s", moved.content, want)
			}
			if moved.path != path || moved.mode != 0o600 {
				t.Errorf("moved to %s with permissions %o, want %s and 600", moved.path, moved.mode, path)
			}
			if got := importedPath(moved.syntax.Imports[0]); got != tt.want {
				t.Errorf("parsed import = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDecoupleModuleRejectsOutputInsideSource(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.25.2\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}

	output := filepath.Join("internal", "modules", "user", "standalone")
	err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: output, Port: ":8080", Transport: "http", Router: routerChi})
	if err == nil || !strings.Contains(err.Error(), "inside source") {
		t.Fatalf("DecoupleModule() error = %v, want source containment error", err)
	}
	if _, statErr := os.Lstat(output); !os.IsNotExist(statErr) {
		t.Fatalf("nested output was created; stat error = %v", statErr)
	}
}

func TestDecoupleModuleRollsBackFailedGeneration(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.25.2\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}

	err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: "output", Port: ":8080", Transport: "http", Router: routerChi, LocalFW: frameworkRoot(t)})
	if err == nil || !strings.Contains(err.Error(), "add local module replacements") {
		t.Fatalf("DecoupleModule() error = %v, want go mod edit error", err)
	}
	if _, statErr := os.Lstat("output"); !os.IsNotExist(statErr) {
		t.Fatalf("incomplete output was not removed; stat error = %v", statErr)
	}
}

func TestDecoupleCopiesTheModulesProtoFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	if err := NewModule(io.Discard, "order", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	proto := func(goPackage string) string {
		return "syntax = \"proto3\";\n\npackage example.v1;\n\noption go_package = \"" + goPackage + "\";\n\nmessage Item {}\n"
	}
	copied := map[string]string{
		"order/v1/order.proto":  "example.com/app/internal/modules/order/pb;orderpb",
		"order/v1/events.proto": "example.com/app/internal/modules/order/events",
	}
	for path, goPackage := range copied {
		writeFixture(t, filepath.Join("proto", path), proto(goPackage))
	}
	notCopied := []string{"user/v1/user.proto", "orders/v1/orders.proto", "google/api/http.proto", "notes.proto"}
	writeFixture(t, filepath.Join("proto", notCopied[0]), proto("example.com/app/internal/modules/user/pb"))
	writeFixture(t, filepath.Join("proto", notCopied[1]), proto("example.com/app/internal/modules/orders/pb"))
	writeFixture(t, filepath.Join("proto", notCopied[2]), proto("google.golang.org/genproto/googleapis/api/annotations;annotations"))
	writeFixture(t, filepath.Join("proto", notCopied[3]), "syntax = \"proto3\";\n")

	if err := DecoupleModule(io.Discard, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatalf("DecoupleModule() error = %v", err)
	}
	for path, goPackage := range copied {
		content, err := os.ReadFile(filepath.Join("output", "proto", path))
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", path, err)
		}
		want := proto(strings.Replace(goPackage, "example.com/app/", "example.com/order-service/", 1))
		if string(content) != want {
			t.Errorf("%s = %q, want %q", path, content, want)
		}
		if source, err := os.ReadFile(filepath.Join("proto", path)); err != nil || string(source) != proto(goPackage) {
			t.Errorf("source %s changed: %q, %v", path, source, err)
		}
	}
	for _, path := range notCopied {
		if _, err := os.Stat(filepath.Join("output", "proto", path)); !os.IsNotExist(err) {
			t.Errorf("copied %s, which isn't the module's: %v", path, err)
		}
	}
}

func TestDecoupledModuleCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping decoupled project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	t.Chdir(t.TempDir())

	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.25.2\n")
	if err := NewModule(io.Discard, "order-item", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}

	// The module's package has lost its word boundaries; decouple reads them
	// back from the type its Service creates, and an empty output means
	// microservices/<name>.
	if err := DecoupleModule(io.Discard, "orderitem", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-item-service", Port: ":8081", Transport: "http", Router: routerChi, LocalFW: frameworkRoot(t)}); err != nil {
		t.Fatalf("DecoupleModule() error = %v", err)
	}
	output := filepath.Join("microservices", "order-item")
	for _, file := range []struct{ path, want string }{
		{"go.mod", "module example.com/order-item-service\n"},
		{filepath.Join("cmd", "main.go"), `"example.com/order-item-service/internal/modules"`},
		{modulesFile, `"example.com/order-item-service/internal/modules/orderitem"`},
		{modulesFile, "orderitem.New(),"},
		{"Dockerfile", `ENTRYPOINT ["/app"]`},
		{filepath.Join("internal", "modules", "orderitem", "orderitem_module.go"), `const Name fw.ModuleName = "order-item"`},
	} {
		content, err := os.ReadFile(filepath.Join(output, file.path))
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", file.path, err)
		}
		if !strings.Contains(string(content), file.want) {
			t.Errorf("%s missing %q:\n%s", file.path, file.want, content)
		}
	}
	assertPortableLocalReplacements(t, output, routerChi, frameworkRoot(t))
	assertDevelopmentFiles(t, output)
	if err := runGo(output, "mod", "tidy"); err != nil {
		t.Fatalf("tidy decoupled module: %v", err)
	}
	if err := runGo(output, "test", "./..."); err != nil {
		t.Fatalf("decoupled module does not compile: %v", err)
	}
}

func TestDecoupledGRPCModuleNeedsNoRouterAdapter(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping decoupled project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	t.Chdir(t.TempDir())

	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.25.2\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	writeFixture(t, filepath.Join("internal", "modules", "user", "user_grpc.go"), `package user

import "google.golang.org/grpc"

func (m *Module) RegisterGRPC(*grpc.Server) {}
`)
	writeDecoupleAssetFixture(t)

	output := filepath.Join("microservices", "user-grpc")
	if err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: output, Port: ":9090", Transport: "grpc", Router: "unused-router", LocalFW: frameworkRoot(t)}); err != nil {
		t.Fatalf("DecoupleModule() error = %v", err)
	}
	assertPortableLocalReplacements(t, output, "", frameworkRoot(t))
	if err := runGo(output, "mod", "tidy"); err != nil {
		t.Fatalf("tidy decoupled gRPC module: %v", err)
	}
	if err := runGo(output, "test", "./..."); err != nil {
		t.Fatalf("decoupled gRPC module does not compile: %v", err)
	}
	goMod, err := os.ReadFile(filepath.Join(output, "go.mod"))
	if err != nil {
		t.Fatalf("ReadFile(go.mod) error = %v", err)
	}
	if strings.Contains(string(goMod), "fw/adapters/") {
		t.Errorf("decoupled gRPC module retained router adapter:\n%s", goMod)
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
