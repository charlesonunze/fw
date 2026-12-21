package generator

import (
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
	ProjectName string
	ModulePath  string
	Router      string // chi or gin, for the HTTP transport
	Transport   string // http or grpc
	Port        string // the listen address, e.g. ":8080"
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
		if _, err := validateLocalReplacements(router, localFWPath); err != nil {
			return err
		}
	}
	if err := createGeneratedDir(name); err != nil {
		return err
	}
	defer cleanupGeneratedDir(name, &err)

	data := projectData{
		ProjectName: name,
		ModulePath:  modulePath,
		Router:      router,
		Transport:   "http",
		Port:        ":8080",
	}

	mainPath := filepath.Join(name, "cmd", "main.go")
	fmt.Fprintf(w, "  create %s\n", mainPath)
	if err = writeTemplate(mainPath, projectMainTmpl, data); err != nil {
		return err
	}
	modulesPath := filepath.Join(name, modulesFile)
	fmt.Fprintf(w, "  create %s\n", modulesPath)
	if err = writeFileExclusive(modulesPath, []byte(modulesFileContent), 0o644); err != nil {
		return err
	}
	if err = writeDevelopmentFiles(w, name); err != nil {
		return err
	}
	if err = writeRouterMetadata(name, router); err != nil {
		return err
	}

	fmt.Fprintf(w, "  init   go mod\n")
	if err = runGo(name, "mod", "init", modulePath); err != nil {
		return fmt.Errorf("initialize go module: %w", err)
	}

	if localFWPath != "" {
		if err = addLocalReplacements(w, name, router, localFWPath); err != nil {
			return err
		}
	} else if err = pinFWModules(w, name, fwImportPath, adapterModule(router)); err != nil {
		return err
	}

	fmt.Fprintf(w, "  tidy   go mod\n")
	if err = runGo(name, "mod", "tidy"); err != nil {
		return fmt.Errorf("tidy go module: %w", err)
	}
	exposedPort, err := validatePort(data.Port)
	if err != nil {
		return err
	}
	if err = writeDockerFiles(w, name, exposedPort); err != nil {
		return err
	}

	fmt.Fprintf(w, "\nProject %q created successfully!\n", name)
	fmt.Fprintf(w, "\n  cd %s\n  fw generate module <name>\n  fw generate service <name>\n  fw dev\n\n", name)

	return nil
}

// The gRPC transport is a module of its own, in this directory of fw's
// repository.
const (
	grpcTransportModule = "github.com/charlesonunze/fw/transport/grpc"
	grpcTransportDir    = "transport/grpc"
)

func validateRouter(router string) error {
	switch router {
	case routerChi, routerGin:
		return nil
	default:
		return fmt.Errorf("unsupported router %q: use chi or gin", router)
	}
}

func addLocalReplacements(w io.Writer, projectDir, router, localFWPath string) error {
	absFWPath, err := validateLocalReplacements(router, localFWPath)
	if err != nil {
		return err
	}
	relFWPath, err := relativeReplacementPath(projectDir, absFWPath)
	if err != nil {
		return fmt.Errorf("resolve local fw replacement: %w", err)
	}

	fmt.Fprintf(w, "  edit   go mod (local replacements)\n")
	args := []string{
		"mod", "edit",
		"-require=github.com/charlesonunze/fw@v0.0.0",
		"-replace=github.com/charlesonunze/fw=" + relFWPath,
	}
	// A gRPC module added later builds against the local transport too.
	grpcPath, err := relativeReplacementPath(projectDir, filepath.Join(absFWPath, grpcTransportDir))
	if err != nil {
		return fmt.Errorf("resolve local gRPC transport replacement: %w", err)
	}
	args = append(args, "-replace="+grpcTransportModule+"="+grpcPath)
	if router != "" {
		adapterPath, err := relativeReplacementPath(projectDir, filepath.Join(absFWPath, "adapters", router))
		if err != nil {
			return fmt.Errorf("resolve local %s adapter replacement: %w", router, err)
		}
		args = append(args,
			"-require="+adapterModule(router)+"@v0.0.0",
			"-replace="+adapterModule(router)+"="+adapterPath,
		)
	}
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

func validateLocalReplacements(router, localFWPath string) (string, error) {
	absFWPath, err := filepath.Abs(localFWPath)
	if err != nil {
		return "", fmt.Errorf("resolve local fw path: %w", err)
	}
	if err := checkLocalModule(absFWPath, "fw"); err != nil {
		return "", err
	}
	if err := checkLocalModule(filepath.Join(absFWPath, grpcTransportDir), "gRPC transport"); err != nil {
		return "", err
	}
	if router != "" {
		if err := checkLocalModule(filepath.Join(absFWPath, "adapters", router), router+" adapter"); err != nil {
			return "", err
		}
	}
	return absFWPath, nil
}

// checkLocalModule reports an error unless dir holds a go.mod, naming the
// module as what.
func checkLocalModule(dir, what string) error {
	info, err := os.Lstat(filepath.Join(dir, "go.mod"))
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("go.mod is not a regular file")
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

// projectMainTmpl is the cmd/main.go that fw new writes, and fw decouple too,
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

	// fw generate module adds each new module to modules.All.
	if err := app.RegisterModules(modules.All()...); err != nil {
		log.Fatal(err)
	}

	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
}
`
