package generator

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// DefaultRouter is used when fw new is called without --router.
	DefaultRouter = "chi"

	routerChi = "chi"
	routerGin = "gin"
)

type projectData struct {
	ModulePath string
	Router     string // chi or gin, for the HTTP transport
	Transport  string // http or grpc
	Port       string // the listen address, e.g. ":8080"
}

// NewProject scaffolds a runnable project using the selected router adapter.
// If localFWPath is non-empty, replace directives point to the local framework
// and adapter modules.
func NewProject(w io.Writer, name, modulePath, router, localFWPath string) (err error) {
	if err := validateProjectName(name); err != nil {
		return err
	}
	if err := validateModulePath(modulePath); err != nil {
		return err
	}
	if err := validateRouter(router); err != nil {
		return err
	}
	if localFWPath != "" {
		if err := checkLocalFW(localFWPath, router); err != nil {
			return err
		}
	}
	const port = "8080"
	main, err := render(filepath.Join(name, "cmd", "main.go"), projectMainTmpl, projectData{
		ModulePath: modulePath,
		Router:     router,
		Transport:  ModuleTransportHTTP,
		Port:       ":" + port,
	})
	if err != nil {
		return err
	}
	modules := &projectFile{path: filepath.Join(name, modulesFile), content: []byte(modulesFileContent)}

	if err := createGeneratedDir(name); err != nil {
		return err
	}
	defer cleanupGeneratedDir(name, &err)
	if err := createFiles(w, "", main, modules); err != nil {
		return err
	}
	if err := writeDevelopmentFiles(w, name); err != nil {
		return err
	}
	if err := writeRouterMetadata(name, router); err != nil {
		return err
	}
	fmt.Fprintf(w, "  init   go mod\n")
	if err := runGo(name, "mod", "init", modulePath); err != nil {
		return fmt.Errorf("initialize go module: %w", err)
	}
	if err := requireFW(w, name, router, localFWPath); err != nil {
		return err
	}
	fmt.Fprintf(w, "  tidy   go mod\n")
	if err := runGo(name, "mod", "tidy"); err != nil {
		return fmt.Errorf("tidy go module: %w", err)
	}
	if err := writeDockerFiles(w, name, port); err != nil {
		return err
	}

	fmt.Fprintf(w, "\nProject %q created successfully!\n", name)
	fmt.Fprintf(w, "\n  cd %s\n  fw gen module <name>\n  fw gen service <name>\n  fw dev\n\n", name)

	return nil
}

func validateRouter(router string) error {
	switch router {
	case routerChi, routerGin:
		return nil
	default:
		return fmt.Errorf("unsupported router %q: use chi or gin", router)
	}
}

// requireFW makes the project in dir require fw and the module that serves
// it: the router's adapter, or the gRPC transport when router is empty. They
// come from the checkout at localFWPath if there is one, and otherwise have
// the CLI's own version.
func requireFW(w io.Writer, dir, router, localFWPath string) error {
	if localFWPath != "" {
		return addLocalReplacements(w, dir, router, localFWPath)
	}
	server := grpcTransportModule
	if router != "" {
		server = adapterModule(router)
	}
	return pinFWModules(w, dir, fwImportPath, server)
}

func addLocalReplacements(w io.Writer, projectDir, router, localFWPath string) error {
	args := []string{"mod", "edit", "-require=" + fwImportPath + "@v0.0.0"}
	// A gRPC module added later builds against the local transport too.
	modules := []string{fwImportPath, grpcTransportModule}
	if router != "" {
		args = append(args, "-require="+adapterModule(router)+"@v0.0.0")
		modules = append(modules, adapterModule(router))
	}
	for _, module := range modules {
		dir := filepath.Join(localFWPath, strings.TrimPrefix(module, fwImportPath))
		path, err := relativeReplacementPath(projectDir, dir)
		if err != nil {
			return fmt.Errorf("locate %s from %s: %w", dir, projectDir, err)
		}
		args = append(args, "-replace="+module+"="+path)
	}
	fmt.Fprintf(w, "  edit   go mod (local replacements)\n")
	if err := runGo(projectDir, args...); err != nil {
		return fmt.Errorf("add local module replacements: %w", err)
	}
	return nil
}

func relativeReplacementPath(projectDir, target string) (string, error) {
	absProjectDir, err := filepath.Abs(projectDir)
	if err != nil {
		return "", err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(absProjectDir, absTarget)
	if err != nil {
		return "", err
	}
	separator := string(filepath.Separator)
	if relative != "." && relative != ".." &&
		!strings.HasPrefix(relative, "."+separator) &&
		!strings.HasPrefix(relative, ".."+separator) {
		relative = "." + separator + relative
	}
	return filepath.ToSlash(relative), nil
}

// checkLocalFW reports an error unless the checkout at localFWPath has the
// modules that addLocalReplacements points to.
func checkLocalFW(localFWPath, router string) error {
	root, err := filepath.Abs(localFWPath)
	if err != nil {
		return fmt.Errorf("resolve local fw path: %w", err)
	}
	if err := checkLocalModule(root, "fw"); err != nil {
		return err
	}
	if err := checkLocalModule(filepath.Join(root, "transport", "grpc"), "gRPC transport"); err != nil {
		return err
	}
	if router == "" {
		return nil
	}
	return checkLocalModule(filepath.Join(root, "adapters", router), router+" adapter")
}

// checkLocalModule reports an error unless dir holds a go.mod, naming the
// module as what.
func checkLocalModule(dir, what string) error {
	info, err := os.Lstat(filepath.Join(dir, "go.mod"))
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("go.mod is not a regular file")
	}
	if err != nil {
		return fmt.Errorf("local %s path %q does not contain go.mod: %w", what, dir, err)
	}
	return nil
}

func runGo(dir string, args ...string) error {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// projectMainTmpl is the cmd/main.go that fw new writes, and fw dec too,
// for an HTTP or a gRPC service. It registers the modules that
// internal/modules lists.
var projectMainTmpl = `package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/charlesonunze/fw"
{{- if eq .Transport "grpc" }}
	fwgrpc "github.com/charlesonunze/fw/transport/grpc"
{{- else if eq .Router "chi" }}
	fwrouter "github.com/charlesonunze/fw/adapters/chi"
	fwhttp "github.com/charlesonunze/fw/transport/http"
	"github.com/go-chi/chi/v5"
{{- else }}
	fwrouter "github.com/charlesonunze/fw/adapters/gin"
	fwhttp "github.com/charlesonunze/fw/transport/http"
	"github.com/gin-gonic/gin"
{{- end }}

	"{{ .ModulePath }}/internal/modules"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

{{- if eq .Transport "grpc" }}
	grpcTransport := fwgrpc.New(fwgrpc.Config{
		Addr: "{{ .Port }}",
	})
	app := fw.New(fw.Config{
		Transports: []fw.Transport{grpcTransport},
	})
{{- else }}
{{- if eq .Router "chi" }}
	router := chi.NewRouter()
{{- else }}
	// Gin starts in debug mode, which prints a warning and every route.
	// Set GIN_MODE=debug to get that back.
	if os.Getenv(gin.EnvGinMode) == "" {
		gin.SetMode(gin.ReleaseMode)
	}
	router := gin.New()
{{- end }}
	httpTransport := fwhttp.New(fwrouter.NewAdapter(router), fwhttp.Config{
		Addr: "{{ .Port }}",
	})
	app := fw.New(fw.Config{
		Transports: []fw.Transport{httpTransport},
	})
{{- end }}

	// fw gen module adds each new module to modules.All.
	if err := app.RegisterModules(modules.All()...); err != nil {
		log.Fatal(err)
	}

	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
}
`
