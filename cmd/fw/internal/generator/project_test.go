package generator

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestProjectMainTemplateSupportsRouters(t *testing.T) {
	tests := []struct {
		name       string
		router     string
		wantImport string
		wantSetup  string
		wantConfig string
	}{
		{
			name:       "chi",
			router:     routerChi,
			wantImport: `"github.com/go-chi/chi/v5"`,
			wantSetup:  "router := chi.NewRouter()",
			wantConfig: "app := fw.New(fw.Config{",
		},
		{
			name:       "gin",
			router:     routerGin,
			wantImport: `"github.com/gin-gonic/gin"`,
			wantSetup:  "router := gin.New()",
			wantConfig: "app := fw.New(fw.Config{",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			main, err := render("main.go", projectMainTmpl, projectData{ModulePath: "example.com/app", Router: tt.router})
			if err != nil {
				t.Fatalf("render() error = %v", err)
			}
			content := main.content
			if !strings.Contains(string(content), tt.wantImport) {
				t.Errorf("generated main missing import %s:\n%s", tt.wantImport, content)
			}
			if !strings.Contains(string(content), tt.wantSetup) {
				t.Errorf("generated main missing setup %q:\n%s", tt.wantSetup, content)
			}
			if !strings.Contains(string(content), tt.wantConfig) {
				t.Errorf("generated main missing config %q:\n%s", tt.wantConfig, content)
			}
			for _, want := range []string{`"example.com/app/internal/modules"`, "app.RegisterModules(modules.All()...)"} {
				if !strings.Contains(string(content), want) {
					t.Errorf("generated main doesn't register the modules file's modules; missing %q:\n%s", want, content)
				}
			}
			releaseMode := "if os.Getenv(gin.EnvGinMode) == \"\" {\n\t\tgin.SetMode(gin.ReleaseMode)\n\t}\n\trouter := gin.New()"
			if got := strings.Contains(string(content), releaseMode); got != (tt.router == routerGin) {
				t.Errorf("generated main sets gin's release mode = %v, want %v:\n%s", got, tt.router == routerGin, content)
			}
		})
	}
}

func TestValidateRouter(t *testing.T) {
	for _, router := range []string{routerChi, routerGin} {
		if err := validateRouter(router); err != nil {
			t.Errorf("validateRouter(%q) error = %v", router, err)
		}
	}
	if err := validateRouter("echo"); err == nil {
		t.Fatal("validateRouter(echo) error = nil, want unsupported router error")
	}
}

func TestNewProjectCompilesAndServesNativeRoutes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)

	for _, router := range []string{routerChi, routerGin} {
		t.Run(router, func(t *testing.T) {
			workspace := t.TempDir()
			t.Chdir(workspace)

			project := router + "-app"
			if err := NewProject(io.Discard, project, "example.com/"+project, router, root); err != nil {
				t.Fatalf("NewProject() error = %v", err)
			}
			assertPortableLocalReplacements(t, project, router, root)
			modules, err := os.ReadFile(filepath.Join(project, modulesFile))
			if err != nil || string(modules) != modulesFileContent {
				t.Fatalf("NewProject() wrote %s = %q (error %v), want the modules file template", modulesFile, modules, err)
			}

			t.Chdir(filepath.Join(workspace, project))
			assertDevelopmentFiles(t, ".")
			if err := NewService(io.Discard, "mailer", "example.com/"+project); err != nil {
				t.Fatalf("NewService() error = %v", err)
			}
			if err := NewModule(io.Discard, "user", "example.com/"+project, ModuleConfig{}); err != nil {
				t.Fatalf("NewModule() error = %v", err)
			}
			writeNativeRouteTest(t, ".", "example.com/"+project+"/internal/modules/user", router)
			if got, err := ResolveRouter(".", ""); err != nil || got != router {
				t.Fatalf("project router = %q, %v; want %q", got, err, router)
			}
			if err := runGo(".", "test", "./..."); err != nil {
				t.Fatalf("generated %s project does not compile: %v", router, err)
			}
			// An HTTP app's module graph holds fw, the adapter and the
			// router, but not the CLI's cobra or the gRPC transport's grpc.
			// (x/mod, the CLI's other dependency, reaches gin's graph
			// through gin's own dependencies.)
			graph, err := exec.Command("go", "list", "-m", "all").Output()
			if err != nil {
				t.Fatalf("go list -m all: %v", err)
			}
			for _, line := range strings.Split(string(graph), "\n") {
				switch module, _, _ := strings.Cut(line, " "); module {
				case "github.com/spf13/cobra", "google.golang.org/grpc":
					t.Errorf("generated %s project's module graph has %s", router, module)
				}
			}
		})
	}
}

func writeNativeRouteTest(t *testing.T, dir, userImport, router string) {
	t.Helper()
	data := struct{ UserImport, Router string }{userImport, router}
	writeTemplateFixture(t, filepath.Join(dir, "native_routes_test.go"), nativeRoutesTestTmpl, data)
}

const nativeRoutesTestTmpl = `package application_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	user "{{ .UserImport }}"
	"github.com/charlesonunze/fw"
	fwrouter "github.com/charlesonunze/fw/adapters/{{ .Router }}"
	{{- if eq .Router "gin" }}
	"github.com/gin-gonic/gin"
	{{- else }}
	"github.com/go-chi/chi/v5"
	{{- end }}
)

func TestNativeUserRoute(t *testing.T) {
	deps := &fw.Deps{Services: fw.NewServiceRegistry()}
	module := user.New()
	if err := module.Register(deps); err != nil { t.Fatal(err) }
	t.Cleanup(func() { if err := module.Close(); err != nil { t.Error(err) } })
	if err := module.Init(t.Context(), deps); err != nil { t.Fatal(err) }
	service, err := fw.GetService[user.Service](deps.Services)
	if err != nil { t.Fatal(err) }
	entity := &user.User{}
	if err := service.Create(t.Context(), entity); err != nil { t.Fatal(err) }
	{{- if eq .Router "gin" }}
	gin.SetMode(gin.TestMode)
	adapter := fwrouter.NewAdapter(gin.New())
	{{- else }}
	adapter := fwrouter.NewAdapter(chi.NewRouter())
	{{- end }}
	if err := adapter.RegisterModules([]fw.Module{module}); err != nil { t.Fatal(err) }
	recorder := httptest.NewRecorder()
	adapter.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/user/"+entity.ID, nil))
	if recorder.Code != http.StatusOK { t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body) }
	var got user.User
	if err := json.NewDecoder(recorder.Body).Decode(&got); err != nil { t.Fatal(err) }
	if got.ID != entity.ID { t.Fatalf("ID = %q, want %q", got.ID, entity.ID) }
}
`

func TestRelativeReplacementPath(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "apps", "todo")

	tests := []struct {
		name   string
		target string
		want   string
	}{
		{name: "sibling", target: filepath.Join(root, "apps", "fw"), want: "../fw"},
		{name: "child", target: filepath.Join(project, "local", "fw"), want: "./local/fw"},
		{name: "same directory", target: project, want: "."},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := relativeReplacementPath(project, tt.target)
			if err != nil {
				t.Fatalf("relativeReplacementPath() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("relativeReplacementPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGeneratedAlternativeModuleTransportsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)

	for _, transport := range []string{ModuleTransportNone, ModuleTransportGRPC} {
		t.Run(transport, func(t *testing.T) {
			if transport == ModuleTransportGRPC {
				if err := checkProtoTools(); err != nil {
					t.Skip(err)
				}
			}

			workspace := t.TempDir()
			t.Chdir(workspace)
			project := transport + "-app"
			modulePath := "example.com/" + project
			if err := NewProject(io.Discard, project, modulePath, routerChi, root); err != nil {
				t.Fatalf("NewProject() error = %v", err)
			}

			t.Chdir(filepath.Join(workspace, project))
			if err := NewModule(io.Discard, "user", modulePath, ModuleConfig{Transport: transport}); err != nil {
				t.Fatalf("NewModule() error = %v", err)
			}
			if err := runGo(".", "mod", "tidy"); err != nil {
				t.Fatalf("tidy generated %s module dependencies: %v", transport, err)
			}
			if err := runGo(".", "test", "./..."); err != nil {
				t.Fatalf("generated %s module does not compile: %v", transport, err)
			}
		})
	}
}

func TestNewProjectRejectsUnsafeInputBeforeCreatingFiles(t *testing.T) {
	workspace := t.TempDir()
	t.Chdir(workspace)

	if err := NewProject(io.Discard, "../escape", "example.com/app", routerChi, ""); err == nil {
		t.Fatal("NewProject() error = nil, want invalid project name error")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(workspace), "escape")); !os.IsNotExist(err) {
		t.Fatalf("unsafe project path was created; stat error = %v", err)
	}

	if err := NewProject(io.Discard, "todo", "example.com/app\nreplace evil.invalid => /tmp", routerChi, ""); err == nil {
		t.Fatal("NewProject() error = nil, want invalid module path error")
	}
	if _, err := os.Lstat("todo"); !os.IsNotExist(err) {
		t.Fatalf("project was created for invalid module path; stat error = %v", err)
	}
}

// A local fw has to have every module that go.mod's replace directives name.
func TestLocalFWNeedsItsModules(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ missing, add string }{
		{"local fw path", "go.mod"},
		{"local gRPC transport path", "transport/grpc/go.mod"},
		{"local chi adapter path", "adapters/chi/go.mod"},
	} {
		err := NewProject(io.Discard, "todo", "example.com/todo", routerChi, "fw")
		if err == nil || !strings.Contains(err.Error(), tt.missing) {
			t.Errorf("NewProject() error = %v, want %q", err, tt.missing)
		}
		err = DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user", Output: "todo", Port: ":8081", Transport: "http", Router: routerChi, LocalFW: "fw"})
		if err == nil || !strings.Contains(err.Error(), tt.missing) {
			t.Errorf("DecoupleModule() error = %v, want %q", err, tt.missing)
		}
		if _, err := os.Lstat("todo"); !os.IsNotExist(err) {
			t.Fatalf("project was created without a local fw; stat error = %v", err)
		}
		writeFixture(t, filepath.Join("fw", filepath.FromSlash(tt.add)), "")
	}
	if err := checkLocalFW("fw", routerChi); err != nil {
		t.Errorf("checkLocalFW() = %v, want nil for a complete checkout", err)
	}
}

func TestNewProjectRollsBackFailedGeneration(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())

	err := NewProject(io.Discard, "todo", "example.com/todo", routerChi, "")
	if err == nil || !strings.Contains(err.Error(), "initialize go module") {
		t.Fatalf("NewProject() error = %v, want go mod initialization error", err)
	}
	if _, statErr := os.Lstat("todo"); !os.IsNotExist(statErr) {
		t.Fatalf("incomplete project was not removed; stat error = %v", statErr)
	}
}

func frameworkRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not determine generator test path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
}

func assertPortableLocalReplacements(t *testing.T, projectDir, router, fwPath string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(projectDir, "go.mod"))
	if err != nil {
		t.Fatalf("ReadFile(go.mod) error = %v", err)
	}
	goMod := string(content)

	relFWPath, err := relativeReplacementPath(projectDir, fwPath)
	if err != nil {
		t.Fatalf("relativeReplacementPath(fw) error = %v", err)
	}
	if filepath.IsAbs(filepath.FromSlash(relFWPath)) {
		t.Fatalf("fw replacement path is absolute: %q", relFWPath)
	}
	wantFW := "replace github.com/charlesonunze/fw => " + relFWPath
	if !strings.Contains(goMod, wantFW) {
		t.Fatalf("go.mod missing relative fw replacement %q:\n%s", wantFW, goMod)
	}

	relGRPCPath, err := relativeReplacementPath(projectDir, filepath.Join(fwPath, "transport", "grpc"))
	if err != nil {
		t.Fatalf("relativeReplacementPath(gRPC transport) error = %v", err)
	}
	wantGRPC := "replace github.com/charlesonunze/fw/transport/grpc => " + relGRPCPath
	if !strings.Contains(goMod, wantGRPC) {
		t.Fatalf("go.mod missing relative gRPC transport replacement %q:\n%s", wantGRPC, goMod)
	}

	if router == "" {
		return
	}
	relAdapterPath, err := relativeReplacementPath(projectDir, filepath.Join(fwPath, "adapters", router))
	if err != nil {
		t.Fatalf("relativeReplacementPath(adapter) error = %v", err)
	}
	if filepath.IsAbs(filepath.FromSlash(relAdapterPath)) {
		t.Fatalf("adapter replacement path is absolute: %q", relAdapterPath)
	}
	wantAdapter := "replace github.com/charlesonunze/fw/adapters/" + router + " => " + relAdapterPath
	if !strings.Contains(goMod, wantAdapter) {
		t.Fatalf("go.mod missing relative adapter replacement %q:\n%s", wantAdapter, goMod)
	}
}
