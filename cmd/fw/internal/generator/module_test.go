package generator

import (
	"bytes"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNewModuleCreatesFlatPrefixedPackage(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}

	base := filepath.Join("internal", "modules", "user")
	want := []string{
		"user_http.go",
		"user_model.go",
		"user_module.go",
		"user_repository.go",
		"user_repository_memory.go",
		"user_service.go",
		"user_service_test.go",
	}

	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatalf("ReadDir(%q) error = %v", base, err)
	}

	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			t.Fatalf("generated unexpected subdirectory %q", entry.Name())
		}
		if !strings.HasPrefix(entry.Name(), "user_") {
			t.Errorf("generated file %q without module prefix", entry.Name())
		}
		got = append(got, entry.Name())

		path := filepath.Join(base, entry.Name())
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly)
		if err != nil {
			t.Errorf("ParseFile(%q) error = %v", path, err)
			continue
		}
		wantPackage := "user"
		if strings.HasSuffix(entry.Name(), "_test.go") {
			wantPackage = "user_test"
		}
		if file.Name.Name != wantPackage {
			t.Errorf("package in %q = %q, want %s", path, file.Name.Name, wantPackage)
		}
	}

	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("generated files = %v, want %v", got, want)
	}

	wiring, err := os.ReadFile(filepath.Join(base, "user_module.go"))
	if err != nil {
		t.Fatalf("ReadFile(user_module.go) error = %v", err)
	}
	for _, declaration := range []string{
		`const Name fw.ModuleName = "user"`,
		"func (m *Module) Imports() []fw.ModuleName",
		"service Service",
		"logger  *slog.Logger",
		"func (m *Module) Register(deps *fw.Deps) error",
		"m.logger = deps.Logger",
		"fw.As[Service]()",
		"func (m *Module) Init(context.Context, *fw.Deps) error { return nil }",
	} {
		if !strings.Contains(string(wiring), declaration) {
			t.Errorf("generated module missing %q:\n%s", declaration, wiring)
		}
	}
	for _, unexpected := range []string{"RegisterRoutes", "HTTPHandler", "chi"} {
		if strings.Contains(string(wiring), unexpected) {
			t.Errorf("generated module file holds transport code %q:\n%s", unexpected, wiring)
		}
	}

	service, err := os.ReadFile(filepath.Join(base, "user_service.go"))
	if err != nil {
		t.Fatalf("ReadFile(user_service.go) error = %v", err)
	}
	for _, declaration := range []string{
		"type Service interface",
		"fw.Service",
		"type service struct",
		"func NewService(repo Repository) Service",
		"func (*service) Name() string { return string(Name) }",
	} {
		if !strings.Contains(string(service), declaration) {
			t.Errorf("generated service missing %q:\n%s", declaration, service)
		}
	}
	if strings.Contains(string(service), "var _ Service") {
		t.Errorf("generated service keeps a redundant interface check:\n%s", service)
	}

	handler, err := os.ReadFile(filepath.Join(base, "user_http.go"))
	if err != nil {
		t.Fatalf("ReadFile(user_http.go) error = %v", err)
	}
	for _, declaration := range []string{
		"func (m *Module) RegisterRoutes(r chi.Router)",
		"h := NewHTTPHandler(m.service, m.logger)",
		`r.Route("/user", func(r chi.Router) {`,
		`r.Post("/", h.Create)`,
		`r.Get("/{id}", h.GetByID)`,
		"func NewHTTPHandler(service Service, logger *slog.Logger) *HTTPHandler",
	} {
		if !strings.Contains(string(handler), declaration) {
			t.Errorf("generated HTTP handler missing %q:\n%s", declaration, handler)
		}
	}
}

func TestNewModuleGeneratesAServiceTest(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := NewModule(io.Discard, "order-item", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join("internal", "modules", "orderitem", "orderitem_service_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"package orderitem_test",
		`"example.com/app/internal/modules/orderitem"`,
		"service := orderitem.NewService(orderitem.NewMemoryRepository())",
		"func TestServiceCreatesAndGetsOrderItem(t *testing.T)",
		"func TestServiceReportsUnknownOrderItem(t *testing.T)",
		"errors.Is(err, orderitem.ErrNotFound)",
	} {
		if !strings.Contains(string(content), want) {
			t.Errorf("generated test missing %q:\n%s", want, content)
		}
	}
}

func TestModuleFileIsTheSameForEveryTransport(t *testing.T) {
	var first []byte
	for _, transport := range []struct{ transport, router string }{
		{ModuleTransportHTTP, routerChi},
		{ModuleTransportHTTP, routerGin},
		{ModuleTransportGRPC, ""},
		{ModuleTransportNone, ""},
	} {
		data := moduleData{
			names:      names{Package: "orderitem", Pascal: "OrderItem", Kebab: "order-item", Camel: "orderItem"},
			ModulePath: "example.com/app",
			Transport:  transport.transport,
			Router:     transport.router,
		}
		files, err := renderModuleFiles(data, moduleTemplates(transport.transport, transport.router))
		if err != nil {
			t.Fatal(err)
		}
		module := files[0]
		if filepath.Base(module.path) != "orderitem_module.go" {
			t.Fatalf("first file = %s, want orderitem_module.go", module.path)
		}
		if first == nil {
			first = module.content
			continue
		}
		if !bytes.Equal(module.content, first) {
			t.Errorf("module file for %s %s differs:\n%s\nwant:\n%s", transport.transport, transport.router, module.content, first)
		}
	}
}

func TestNewModuleCreatesTransportlessModule(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := NewModule(io.Discard, "worker", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}

	base := filepath.Join("internal", "modules", "worker")
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatalf("ReadDir(%q) error = %v", base, err)
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	slices.Sort(got)
	want := []string{
		"worker_model.go",
		"worker_module.go",
		"worker_repository.go",
		"worker_repository_memory.go",
		"worker_service.go",
		"worker_service_test.go",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("generated files = %v, want %v", got, want)
	}

	wiring, err := os.ReadFile(filepath.Join(base, "worker_module.go"))
	if err != nil {
		t.Fatalf("ReadFile(worker_module.go) error = %v", err)
	}
	for _, unexpected := range []string{"RegisterRoutes", "RegisterGRPC", "fwhttp", "grpc.Server", "Handler"} {
		if strings.Contains(string(wiring), unexpected) {
			t.Errorf("transportless module contains %q:\n%s", unexpected, wiring)
		}
	}
}

func TestNewModuleCreatesGRPCModule(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26\n")

	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportGRPC}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}

	for _, path := range []string{
		filepath.Join("proto", "user", "v1", "user.proto"),
		filepath.Join("internal", "modules", "user", "user_grpc.go"),
		filepath.Join("internal", "modules", "user", "pb", "user.pb.go"),
		filepath.Join("internal", "modules", "user", "pb", "user_grpc.pb.go"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("generated file %q: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join("internal", "modules", "user", "user_http.go")); !os.IsNotExist(err) {
		t.Fatalf("HTTP handler generated for gRPC module; stat error = %v", err)
	}

	wiring, err := os.ReadFile(filepath.Join("internal", "modules", "user", "user_module.go"))
	if err != nil {
		t.Fatalf("ReadFile(user_module.go) error = %v", err)
	}
	if strings.Contains(string(wiring), "GRPC") || strings.Contains(string(wiring), "fwhttp") {
		t.Errorf("generated gRPC module wiring is incorrect:\n%s", wiring)
	}

	handler, err := os.ReadFile(filepath.Join("internal", "modules", "user", "user_grpc.go"))
	if err != nil {
		t.Fatalf("ReadFile(user_grpc.go) error = %v", err)
	}
	for _, declaration := range []string{
		"type GRPCHandler struct",
		"func NewGRPCHandler(service Service, logger *slog.Logger) *GRPCHandler",
		"func (m *Module) RegisterGRPC(server *grpc.Server)",
		"userpb.RegisterUserServiceServer(server, NewGRPCHandler(m.service, m.logger))",
		"func (h *GRPCHandler) CreateUser(",
		"func (h *GRPCHandler) GetUser(",
		"var _ fwgrpc.Module = (*Module)(nil)",
	} {
		if !strings.Contains(string(handler), declaration) {
			t.Errorf("generated gRPC handler missing %q:\n%s", declaration, handler)
		}
	}
}

// Each transport file asserts that Module implements the interface its
// transport looks for, so a method whose signature drifts fails the build
// instead of the transport skipping the module.
func TestTransportFilesAssertTheirTransportsModule(t *testing.T) {
	n, err := parseName("order-item")
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ transport, router, want string }{
		{ModuleTransportHTTP, routerChi, `fwrouter "github.com/charlesonunze/fw/adapters/chi"`},
		{ModuleTransportHTTP, routerGin, `fwrouter "github.com/charlesonunze/fw/adapters/gin"`},
		{ModuleTransportGRPC, "", `fwgrpc "github.com/charlesonunze/fw/transport/grpc"`},
	} {
		data := moduleData{names: n, ModulePath: "example.com/app", Transport: tt.transport, Router: tt.router}
		files, err := renderModuleFiles(data, []moduleTemplate{transportTemplate(tt.transport, tt.router)})
		if err != nil {
			t.Fatal(err)
		}
		content := string(files[0].content)
		assertion := strings.Fields(tt.want)[0] + ".Module = (*Module)(nil)"
		if !strings.Contains(content, tt.want) || !strings.Contains(content, "var _ "+assertion) {
			t.Errorf("%s file doesn't import %s and assert %s:\n%s", files[0].path, tt.want, assertion, content)
		}
	}
}

func TestNewModuleRollsBackGRPCModuleWhenProtoExists(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	t.Chdir(t.TempDir())
	protoPath := filepath.Join("proto", "user", "v1", "user.proto")
	writeFixture(t, protoPath, "existing")

	err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportGRPC})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("NewModule() error = %v, want existing proto error", err)
	}
	if _, err := os.Lstat(filepath.Join("internal", "modules", "user")); !os.IsNotExist(err) {
		t.Fatalf("incomplete gRPC module was not removed; stat error = %v", err)
	}
	content, err := os.ReadFile(protoPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", protoPath, err)
	}
	if string(content) != "existing" {
		t.Fatalf("existing proto content = %q, want preserved", content)
	}
}

func TestNewModuleGRPCChecksToolsBeforeCreatingFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())

	err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportGRPC})
	if err == nil || !strings.Contains(err.Error(), "missing protoc") {
		t.Fatalf("NewModule() error = %v, want missing protoc error", err)
	}
	if _, err := os.Lstat("internal"); !os.IsNotExist(err) {
		t.Fatalf("module directories created without protobuf tools; stat error = %v", err)
	}
}

func TestModuleTransportValidation(t *testing.T) {
	tests := []struct {
		name      string
		transport string
		want      string
		wantErr   bool
	}{
		{name: "default", want: ModuleTransportHTTP},
		{name: "http", transport: ModuleTransportHTTP, want: ModuleTransportHTTP},
		{name: "grpc", transport: ModuleTransportGRPC, want: ModuleTransportGRPC},
		{name: "none", transport: ModuleTransportNone, want: ModuleTransportNone},
		{name: "unsupported", transport: "graphql", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := moduleTransport(tt.transport)
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "unsupported module transport") {
					t.Fatalf("moduleTransport() error = %v, want unsupported transport error", err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("moduleTransport() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestNewModuleRejectsExistingModule(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatalf("first NewModule() error = %v", err)
	}
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err == nil {
		t.Fatal("second NewModule() error = nil, want existing module error")
	}
}

func TestNewModuleRejectsUnsafeInputBeforeCreatingFiles(t *testing.T) {
	workspace := t.TempDir()
	t.Chdir(workspace)

	if err := NewModule(io.Discard, "../user", "example.com/app", ModuleConfig{Router: routerChi}); err == nil {
		t.Fatal("NewModule() error = nil, want invalid module name error")
	}
	if _, err := os.Lstat("internal"); !os.IsNotExist(err) {
		t.Fatalf("module directories created for invalid name; stat error = %v", err)
	}

	if err := NewModule(io.Discard, "user", "example.com/app\nreplace evil.invalid => /tmp", ModuleConfig{Router: routerChi}); err == nil {
		t.Fatal("NewModule() error = nil, want invalid module path error")
	}
	if _, err := os.Lstat("internal"); !os.IsNotExist(err) {
		t.Fatalf("module directories created for invalid module path; stat error = %v", err)
	}

	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: "graphql"}); err == nil {
		t.Fatal("NewModule() error = nil, want invalid transport error")
	}
	if _, err := os.Lstat("internal"); !os.IsNotExist(err) {
		t.Fatalf("module directories created for invalid transport; stat error = %v", err)
	}
}

func TestNewModuleDerivesEveryNameFromMultiWordInput(t *testing.T) {
	for _, input := range []string{"order-item", "order_item"} {
		t.Run(input, func(t *testing.T) {
			t.Chdir(t.TempDir())

			var buffer bytes.Buffer
			if err := NewModule(&buffer, input, "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
				t.Fatalf("NewModule(%q) error = %v", input, err)
			}
			output := buffer.String()
			for _, want := range []string{
				`Module "order-item" created at ` + filepath.Join("internal", "modules", "orderitem"),
				"package orderitem, type OrderItem, route /order-item",
				`import "example.com/app/internal/modules/orderitem"`,
				"orderitem.New(),",
			} {
				if !strings.Contains(output, want) {
					t.Errorf("NewModule(%q) output missing %q:\n%s", input, want, output)
				}
			}

			base := filepath.Join("internal", "modules", "orderitem")
			entries, err := os.ReadDir(base)
			if err != nil {
				t.Fatalf("ReadDir(%q) error = %v", base, err)
			}
			for _, entry := range entries {
				if !strings.HasPrefix(entry.Name(), "orderitem_") {
					t.Errorf("generated file %q without the package prefix", entry.Name())
				}
				path := filepath.Join(base, entry.Name())
				file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly)
				if err != nil {
					t.Fatalf("ParseFile(%q) error = %v", path, err)
				}
				wantPackage := "orderitem"
				if strings.HasSuffix(entry.Name(), "_test.go") {
					wantPackage = "orderitem_test"
				}
				if file.Name.Name != wantPackage {
					t.Errorf("package in %q = %q, want %s", path, file.Name.Name, wantPackage)
				}
			}

			for file, declarations := range map[string][]string{
				"orderitem_module.go":  {`const Name fw.ModuleName = "order-item"`},
				"orderitem_model.go":   {"type OrderItem struct"},
				"orderitem_service.go": {"func (*service) Name() string { return string(Name) }"},
				"orderitem_http.go":    {`r.Route("/order-item", func(r chi.Router) {`, `"order-item not found"`},
			} {
				content, err := os.ReadFile(filepath.Join(base, file))
				if err != nil {
					t.Fatalf("ReadFile(%q) error = %v", file, err)
				}
				for _, declaration := range declarations {
					if !strings.Contains(string(content), declaration) {
						t.Errorf("%s missing %q:\n%s", file, declaration, content)
					}
				}
			}
		})
	}
}
