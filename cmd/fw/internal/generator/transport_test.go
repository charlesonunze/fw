package generator

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAddTransportAddsHTTPToAModuleWithoutOne(t *testing.T) {
	for _, router := range []string{routerChi, routerGin} {
		t.Run(router, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := NewModule(io.Discard, "order-item", "example.com/app", ModuleConfig{Transport: ModuleTransportNone}); err != nil {
				t.Fatal(err)
			}
			module := filepath.Join("internal", "modules", "orderitem", "orderitem_module.go")
			before, err := os.ReadFile(module)
			if err != nil {
				t.Fatal(err)
			}

			var output bytes.Buffer
			if err := AddTransport(&output, "order-item", "example.com/app", ModuleConfig{Transport: ModuleTransportHTTP, Router: router}); err != nil {
				t.Fatalf("AddTransport() error = %v", err)
			}
			if want := `Module "order-item" now serves HTTP at /order-item`; !strings.Contains(output.String(), want) {
				t.Errorf("AddTransport() output missing %q:\n%s", want, output.String())
			}

			added, err := os.ReadFile(filepath.Join("internal", "modules", "orderitem", "orderitem_http.go"))
			if err != nil {
				t.Fatal(err)
			}
			want, err := render("orderitem_http.go", transportTemplate(ModuleTransportHTTP, router).tmpl, moduleData{
				names:      names{Package: "orderitem", Pascal: "OrderItem", Kebab: "order-item", Camel: "orderItem"},
				ModulePath: "example.com/app",
				Transport:  ModuleTransportHTTP,
				Router:     router,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(added, want.content) {
				t.Errorf("added HTTP file differs from a generated one:\n%s\nwant:\n%s", added, want.content)
			}
			after, err := os.ReadFile(module)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("AddTransport() changed the module file")
			}
		})
	}
}

func TestAddTransportAddsGRPCToAnHTTPModule(t *testing.T) {
	if err := checkProtoTools(); err != nil {
		t.Skip(err)
	}
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	if err := AddTransport(io.Discard, "user", "example.com/app", ModuleConfig{Transport: ModuleTransportGRPC}); err != nil {
		t.Fatalf("AddTransport() error = %v", err)
	}
	// The first gRPC code in the project brings the protoc plugins into
	// go.mod as tools.
	content, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{protocGenGo, protocGenGoGRPC} {
		if !strings.Contains(string(content), tool) {
			t.Errorf("go.mod has no tool %s:\n%s", tool, content)
		}
	}
	for _, path := range []string{
		filepath.Join("proto", "user", "v1", "user.proto"),
		filepath.Join("internal", "modules", "user", "user_grpc.go"),
		filepath.Join("internal", "modules", "user", "user_http.go"),
		filepath.Join("internal", "modules", "user", "pb", "user.pb.go"),
		filepath.Join("internal", "modules", "user", "pb", "user_grpc.pb.go"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected file %q: %v", path, err)
		}
	}
}

func TestAddTransportRefusals(t *testing.T) {
	const oldModule = `package user

import (
	"context"

	"github.com/charlesonunze/fw"
)

const Name fw.ModuleName = "user"

type Module struct {
	service Service
	handler *HTTPHandler
}

func (m *Module) Init(context.Context, *fw.Deps) error { return nil }
`
	tests := []struct {
		name      string
		transport string
		setup     func(t *testing.T)
		want      string
	}{
		{
			name:      "HTTP the module has",
			transport: ModuleTransportHTTP,
			setup:     generateModule(ModuleTransportHTTP),
			want:      `module "user" already has HTTP: ` + filepath.Join("internal", "modules", "user", "user_http.go") + " declares RegisterRoutes",
		},
		{
			name:      "gRPC the module has",
			transport: ModuleTransportGRPC,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_rpc.go"),
					"package user\n\nimport \"google.golang.org/grpc\"\n\nfunc (m *Module) RegisterGRPC(*grpc.Server) {}\n")
			},
			want: `module "user" already has gRPC: ` + filepath.Join("internal", "modules", "user", "user_rpc.go") + " declares RegisterGRPC",
		},
		{
			name:      "the transport's file",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_http.go"), "package user\n")
			},
			want: `can't add HTTP to module "user": ` + filepath.Join("internal", "modules", "user", "user_http.go") + " already exists",
		},
		{
			name:      "a module from fw v0.5",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), oldModule)
			},
			want: `module "user" has no logger field, which the new file uses: add "logger *slog.Logger" to the Module struct in ` +
				filepath.Join("internal", "modules", "user", "user_module.go") + ` and set it in Register with "m.logger = deps.Logger"`,
		},
		{
			name:      "no Module struct",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), "package user\n\ntype Module = int\n")
			},
			want: `module "user" declares no Module struct, which the new file adds methods to`,
		},
		{
			name:      "no Service interface",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(""))
			},
			want: `module "user" declares no Service interface, which the new file calls`,
		},
		{
			name:      "no GetByID",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(
					"type Service interface {\n\tCreate(ctx context.Context, entity *User) error\n}\n"))
			},
			want: `module "user" has no GetByID method in its Service interface in ` +
				filepath.Join("internal", "modules", "user", "user_module.go") + ", which the new file calls",
		},
		{
			name:      "no ErrNotFound",
			transport: ModuleTransportGRPC,
			setup: func(t *testing.T) {
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_module.go"), moduleWithContract(
					"type Service interface {\n\tCreate(ctx context.Context, entity *User) error\n"+
						"\tGetByID(ctx context.Context, id string) (*User, error)\n}\n"))
			},
			want: `module "user" declares no ErrNotFound, which the new file checks for: add var ErrNotFound = errors.New("user not found")`,
		},
		{
			name:      "a name the new file declares",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_helpers.go"), "package user\n\nfunc writeJSON() {}\n")
			},
			want: `can't add HTTP to module "user": package user would declare writeJSON twice, in user_helpers.go and user_http.go`,
		},
		{
			name:      "a test helper the new file declares",
			transport: ModuleTransportHTTP,
			setup: func(t *testing.T) {
				generateModule(ModuleTransportNone)(t)
				writeFixture(t, filepath.Join("internal", "modules", "user", "user_test.go"), "package user\n\ntype HTTPHandler struct{}\n")
			},
			want: "package user would declare HTTPHandler twice",
		},
		{
			name:      "a missing module",
			transport: ModuleTransportHTTP,
			setup:     func(*testing.T) {},
			want:      `module "user" not found`,
		},
		{
			name:      "no transport",
			transport: ModuleTransportNone,
			setup:     generateModule(ModuleTransportNone),
			want:      `unsupported transport "none": use http or grpc`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("PATH", t.TempDir())
			tt.setup(t)
			before := snapshotFiles(t)

			err := AddTransport(io.Discard, "user", "example.com/app", ModuleConfig{Transport: tt.transport, Router: routerChi})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("AddTransport() error = %v, want %q", err, tt.want)
			}
			if after := snapshotFiles(t); !equalSnapshots(before, after) {
				t.Fatalf("AddTransport() changed files when it refused:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

// moduleWithContract returns a module file with the Module struct a
// transport file needs, and the given Service declaration.
func moduleWithContract(service string) string {
	return `package user

import (
	"context"

	"github.com/charlesonunze/fw"
)

type User struct{ ID string }

type Module struct {
	service Service
	logger  fw.Logger
}

` + service + `
var _ context.Context
`
}

func generateModule(transport string) func(t *testing.T) {
	return func(t *testing.T) {
		t.Helper()
		if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Transport: transport, Router: routerChi}); err != nil {
			t.Fatal(err)
		}
	}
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

func equalSnapshots(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for path, content := range a {
		if other, ok := b[path]; !ok || other != content {
			return false
		}
	}
	return true
}
