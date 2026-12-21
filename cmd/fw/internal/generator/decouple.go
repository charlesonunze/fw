package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/version"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

type decoupleData struct {
	names
	ModuleName  string // the new module path, e.g. "github.com/acme/order-item-service"
	Port        string // e.g. ":8081"
	ExposedPort string // e.g. "8081"
	GoVersion   string // e.g. "1.25.2"
}

type clientData struct {
	DepName   string   // e.g. "user"
	DepPascal string   // e.g. "User"
	Methods   []string // e.g. ["GetUser", "CreateUser"]
}

// DecoupleConfig says what fw decouple generates.
type DecoupleConfig struct {
	ModulePath string // the new service's Go module path
	Output     string // its directory; empty means microservices/<name>
	Port       string // its listen address
	Transport  string // http or grpc
	Router     string // chi or gin, for HTTP; empty reads .fw.json
	LocalFW    string // a local fw checkout to build against, if any
}

// DecoupleModule generates a standalone project for the module name of the
// project at modPath.
func DecoupleModule(w io.Writer, name, modPath string, cfg DecoupleConfig) (err error) {
	output, port, transport, router, localFWPath := cfg.Output, cfg.Port, cfg.Transport, cfg.Router, cfg.LocalFW
	if _, err := parseName(name); err != nil {
		return err
	}
	if err := validateModulePath(modPath); err != nil {
		return err
	}
	if cfg.ModulePath == "" {
		return errors.New("the new service's module path is required: pass --module")
	}
	if err := validateModulePath(cfg.ModulePath); err != nil {
		return err
	}
	if transport != "http" && transport != "grpc" {
		return fmt.Errorf("unsupported transport %q: use http or grpc", transport)
	}
	if transport == "http" {
		router, err = ResolveRouter(".", router)
		if err != nil {
			return err
		}
	}
	replacementRouter := router
	if transport == "grpc" {
		replacementRouter = ""
	}
	if localFWPath != "" {
		if _, err := validateLocalReplacements(replacementRouter, localFWPath); err != nil {
			return err
		}
	}
	exposedPort, err := validatePort(port)
	if err != nil {
		return err
	}

	// 1. Verify source module exists and supports the selected transport.
	n, err := existingModule(name)
	if err != nil {
		return err
	}
	supported, err := moduleSupportsTransport(n.Dir, transport, router)
	if err != nil {
		return fmt.Errorf("inspect module transport: %w", err)
	}
	if !supported {
		interfaceName := "fw" + router + ".Module"
		methodName := "RegisterRoutes"
		if transport == "grpc" {
			interfaceName = "fwgrpc.Module"
			methodName = "RegisterGRPC"
		}
		return fmt.Errorf(
			"module %q does not implement %s: add %s before decoupling with --transport %s",
			name,
			interfaceName,
			methodName,
			transport,
		)
	}

	// 2. Guard output path
	if output == "" {
		output = filepath.Join("microservices", n.Kebab)
	}
	sourceDir := moduleDir(n)
	if err := validateOutputPath(output, sourceDir); err != nil {
		return err
	}

	// 3. Detect cross-module dependencies
	deps, err := detectDeps(n.Dir, modPath)
	if err != nil {
		return fmt.Errorf("failed to detect dependencies: %w", err)
	}

	goVersion, err := detectGoVersion()
	if err != nil {
		return err
	}
	data := decoupleData{
		names:       n,
		ModuleName:  cfg.ModulePath,
		Port:        port,
		ExposedPort: exposedPort,
		GoVersion:   goVersion,
	}
	protos, err := moduleProtos(n.Dir, modPath, data.ModuleName)
	if err != nil {
		return fmt.Errorf("find the module's proto files: %w", err)
	}
	if err := createGeneratedDir(output); err != nil {
		return err
	}
	defer cleanupGeneratedDir(output, &err)

	// 4. Copy the module to the same directory of the new project, and its
	// proto files to proto/, rewriting its imports and their go_package.
	fmt.Fprintf(w, "  copy   internal/modules/%s → %s\n", n.Dir, filepath.Join(output, "internal", "modules", n.Dir))
	if err = restructureModule(n.Dir, modPath, data.ModuleName, output); err != nil {
		return fmt.Errorf("failed to restructure module: %w", err)
	}
	for _, proto := range protos {
		path := filepath.Join("proto", proto.path)
		fmt.Fprintf(w, "  copy   %s\n", path)
		if err = writeFileExclusive(filepath.Join(output, path), proto.content, proto.mode); err != nil {
			return err
		}
	}

	// 5. Generate client scaffolds for each dependency, named after the
	// dependency's package and the type its Service creates.
	var clients []string
	for _, dep := range deps {
		depNames, err := readModule(dep)
		if err != nil {
			fmt.Fprintf(w, "  warn   no client for %s: %v\n", dep, err)
			continue
		}
		methods, err := serviceMethods(dep)
		if err != nil {
			fmt.Fprintf(w, "  warn   could not extract methods for %s: %v\n", dep, err)
		}
		cd := clientData{
			DepName:   depNames.Package,
			DepPascal: depNames.Pascal,
			Methods:   methods,
		}
		clients = append(clients, dep)

		clientPath := filepath.Join(output, "internal", "clients", dep, "client.go")
		fmt.Fprintf(w, "  create internal/clients/%s/client.go\n", dep)

		tmpl := clientHTTPTmpl
		if transport == "grpc" {
			tmpl = clientGRPCTmpl
		}

		if err = writeTemplate(clientPath, tmpl, cd); err != nil {
			return err
		}
	}

	// 6. Write the files a fw new project starts with: the same cmd/main.go,
	// and a modules file that lists the module.
	mainPath := filepath.Join("cmd", "main.go")
	fmt.Fprintf(w, "  create %s\n", mainPath)
	if err = writeTemplate(filepath.Join(output, mainPath), projectMainTmpl, projectData{
		ModulePath: data.ModuleName,
		Router:     replacementRouter,
		Transport:  transport,
		Port:       port,
	}); err != nil {
		return err
	}
	modules, err := addToModulesFile([]byte(modulesFileContent), data.ModuleName+"/internal/modules/"+n.Dir, n.Package)
	if err != nil {
		return fmt.Errorf("list the module in %s: %w", modulesFile, err)
	}
	fmt.Fprintf(w, "  create %s\n", modulesFile)
	if err = writeFileExclusive(filepath.Join(output, modulesFile), modules, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(w, "  create Dockerfile\n")
	if err = writeTemplate(filepath.Join(output, "Dockerfile"), decoupleDockerfileTmpl, data); err != nil {
		return err
	}
	if err = writeDevelopmentFiles(w, output); err != nil {
		return err
	}
	if transport == "http" {
		if err = writeRouterMetadata(output, router); err != nil {
			return err
		}
	}

	// Write go.mod (not a template — content is built dynamically)
	fmt.Fprintf(w, "  create go.mod\n")
	if err = writeGoMod(output, data.ModuleName, data.GoVersion); err != nil {
		return err
	}
	if localFWPath != "" {
		if err = addLocalReplacements(w, output, replacementRouter, localFWPath); err != nil {
			return err
		}
	} else {
		pinned := []string{fwImportPath, grpcTransportModule}
		if transport == "http" {
			pinned[1] = adapterModule(router)
		}
		if err = pinFWModules(w, output, pinned...); err != nil {
			return err
		}
	}

	imports, err := findSourceImports(filepath.Join(output, "internal"), modPath)
	if err != nil {
		return fmt.Errorf("inspect copied imports: %w", err)
	}

	// 7. Print summary
	fmt.Fprintf(w, "\nModule %q scaffolded → %s\n\n", n.Kebab, output)
	if len(imports) > 0 {
		fmt.Fprintln(w, "  warn   copied Go files still import source-project packages:")
		for _, imp := range imports {
			fmt.Fprintf(w, "         %s:%d: %s\n", imp.file, imp.line, imp.path)
		}
		fmt.Fprintln(w, "         These imports were not migrated. Wire shared dependencies or remote clients explicitly.")
		fmt.Fprintln(w, "         A replace directive does not bypass Go's internal-package visibility rules.")
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "Next steps:\n\n")
	for i, dep := range clients {
		fmt.Fprintf(w, "  %d. Implement client stubs in %s/internal/clients/%s/client.go\n", i+1, output, dep)
	}
	base := len(clients) + 1
	if len(clients) > 0 {
		fmt.Fprintf(w, "  %d. Update the copied service to use the generated interface\n", base)
		fmt.Fprintf(w, "     instead of the original service registry type\n")
		base++
	}
	if len(imports) > 0 {
		fmt.Fprintf(w, "  %d. Resolve the source-project imports listed above and wire application services.\n", base)
		base++
	}
	fmt.Fprintf(w, "  %d. cd %s && go mod tidy && go build ./...\n\n", base, output)
	fmt.Fprintf(w, "  Run standalone:  fw dev\n")
	fmt.Fprintf(w, "  Build image:     docker build -t %s-service .\n\n", n.Kebab)

	return nil
}

type sourceImport struct {
	file string
	line int
	path string
}

// findSourceImports inspects every copied Go file, including tests and build tags.
func findSourceImports(dir, modPath string) ([]sourceImport, error) {
	var imports []sourceImport
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("refuse to inspect non-regular Go file %s", path)
		}
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse imports from %s: %w", path, err)
		}
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("parse import in %s: %w", path, err)
			}
			if importPath == modPath || strings.HasPrefix(importPath, modPath+"/") {
				imports = append(imports, sourceImport{
					file: path,
					line: fileSet.PositionFor(spec.Pos(), false).Line,
					path: importPath,
				})
			}
		}
		return nil
	})
	return imports, err
}

// serviceMethods returns the business methods of a module's service, from
// every Go file of the module and of a service subdirectory, if it has one.
func serviceMethods(dir string) ([]string, error) {
	base := filepath.Join("internal", "modules", dir)
	var methods []string
	seen := map[string]bool{}
	for _, path := range []string{base, filepath.Join(base, "service")} {
		entries, err := os.ReadDir(path)
		if errors.Is(err, os.ErrNotExist) && path != base {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".go" || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			found, err := extractMethods(filepath.Join(path, entry.Name()))
			if err != nil {
				return nil, err
			}
			for _, method := range found {
				if !seen[method] {
					seen[method] = true
					methods = append(methods, method)
				}
			}
		}
	}
	return methods, nil
}

func moduleSupportsTransport(name, transport, router string) (bool, error) {
	methodName := "RegisterRoutes"
	if transport == "grpc" {
		methodName = "RegisterGRPC"
	}

	dir := filepath.Join("internal", "modules", name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	var moduleType typeReference
	supportedReceivers := make(map[string]methodSet)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !entry.Type().IsRegular() {
			return false, fmt.Errorf("refuse to inspect non-regular Go file %s", path)
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return false, fmt.Errorf("parse %s: %w", path, err)
		}
		imports := importAliases(file)
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if function.Recv == nil && function.Name.Name == "New" && fieldCount(function.Type.Params) == 0 && fieldCount(function.Type.Results) == 1 {
				moduleType, _ = referenceType(function.Type.Results.List[0].Type)
				continue
			}
			if function.Recv != nil && function.Name.Name == methodName && validTransportMethod(function.Type, imports, transport, router) {
				receiver, ok := referenceType(function.Recv.List[0].Type)
				if !ok {
					continue
				}
				methods := supportedReceivers[receiver.name]
				if receiver.pointerDepth == 1 {
					methods.pointer = true
				} else if receiver.pointerDepth == 0 {
					methods.value = true
				}
				supportedReceivers[receiver.name] = methods
			}
		}
	}
	if moduleType.name == "" {
		return false, nil
	}
	methods := supportedReceivers[moduleType.name]
	if moduleType.pointerDepth == 1 {
		return methods.pointer || methods.value, nil
	}
	if moduleType.pointerDepth == 0 {
		return methods.value, nil
	}
	return false, nil
}

type typeReference struct {
	name         string
	pointerDepth int
}

type methodSet struct {
	value   bool
	pointer bool
}

func referenceType(expression ast.Expr) (typeReference, bool) {
	switch value := expression.(type) {
	case *ast.Ident:
		return typeReference{name: value.Name}, true
	case *ast.ParenExpr:
		return referenceType(value.X)
	case *ast.StarExpr:
		reference, ok := referenceType(value.X)
		if !ok {
			return typeReference{}, false
		}
		reference.pointerDepth++
		return reference, true
	case *ast.IndexExpr:
		return referenceType(value.X)
	case *ast.IndexListExpr:
		return referenceType(value.X)
	default:
		return typeReference{}, false
	}
}

func validTransportMethod(function *ast.FuncType, imports map[string]string, transport, router string) bool {
	if fieldCount(function.Params) != 1 || fieldCount(function.Results) != 0 {
		return false
	}
	parameter := function.Params.List[0].Type
	wantImport := "github.com/go-chi/chi/v5"
	wantType := "Router"
	if router == routerGin {
		wantImport = "github.com/gin-gonic/gin"
		wantType = "IRouter"
	}
	if transport == "grpc" {
		pointer, ok := parameter.(*ast.StarExpr)
		if !ok {
			return false
		}
		parameter = pointer.X
		wantImport = "google.golang.org/grpc"
		wantType = "Server"
	}
	selector, ok := parameter.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != wantType {
		return false
	}
	alias, ok := selector.X.(*ast.Ident)
	return ok && imports[alias.Name] == wantImport
}

func fieldCount(fields *ast.FieldList) int {
	if fields == nil {
		return 0
	}
	count := 0
	for _, field := range fields.List {
		if len(field.Names) == 0 {
			count++
		} else {
			count += len(field.Names)
		}
	}
	return count
}

func importAliases(file *ast.File) map[string]string {
	aliases := make(map[string]string)
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		alias := filepath.Base(importPath)
		if importPath == "github.com/go-chi/chi/v5" {
			alias = "chi"
		}
		if spec.Name != nil {
			alias = spec.Name.Name
		}
		aliases[alias] = importPath
	}
	return aliases
}

// detectDeps scans all .go files under internal/modules/<name>/ for imports
// rooted at <modPath>/internal/modules. It supports flat and nested modules.
func detectDeps(name, modPath string) ([]string, error) {
	seen := map[string]bool{}
	var deps []string
	importPrefix := modPath + "/internal/modules/"

	dir := filepath.Join("internal", "modules", name)
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refuse to inspect non-regular Go file %s", path)
		}

		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse imports from %s: %w", path, err)
		}

		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil || !strings.HasPrefix(importPath, importPrefix) {
				continue
			}
			if err := module.CheckImportPath(importPath); err != nil {
				return fmt.Errorf("invalid import %q in %s: %w", importPath, path, err)
			}
			remainder := strings.TrimPrefix(importPath, importPrefix)
			dep, _, _ := strings.Cut(remainder, "/")
			if dep != name && !seen[dep] {
				seen[dep] = true
				deps = append(deps, dep)
			}
		}
		return nil
	})

	sort.Strings(deps)
	return deps, err
}

// extractMethods returns exported business methods declared on a service type.
func extractMethods(path string) ([]string, error) {
	if info, err := os.Lstat(path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refuse to inspect non-regular Go file %s", path)
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return nil, err
	}

	var methods []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || !fn.Name.IsExported() {
			continue
		}
		if fn.Name.Name == "Name" || fn.Name.Name == "Health" || fn.Name.Name == "Close" {
			continue
		}
		receiver := receiverName(fn.Recv.List[0].Type)
		if receiver == "service" || strings.HasSuffix(receiver, "Service") {
			methods = append(methods, fn.Name.Name)
		}
	}

	return methods, nil
}

func receiverName(expr ast.Expr) string {
	reference, ok := referenceType(expr)
	if !ok {
		return ""
	}
	return reference.name
}

// detectGoVersion reads the go version from the current project's go.mod.
func detectGoVersion() (string, error) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	file, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return "", fmt.Errorf("parse go.mod: %w", err)
	}
	if file.Go == nil {
		return "", fmt.Errorf("go directive not found in go.mod")
	}
	if !version.IsValid("go" + file.Go.Version) {
		return "", fmt.Errorf("invalid Go version %q in go.mod", file.Go.Version)
	}
	return file.Go.Version, nil
}

// writeGoMod writes a minimal go.mod for the new standalone project.
func writeGoMod(output, moduleName, goVersion string) error {
	content := fmt.Sprintf("module %s\n\ngo %s\n", moduleName, goVersion)
	path := filepath.Join(output, "go.mod")
	return writeFileExclusive(path, []byte(content), 0o644)
}

// restructureModule copies a module to the same directory of the standalone
// service, internal/modules/<name>, and rewrites the imports of its own
// packages to the new module path.
func restructureModule(name, modPath, moduleName, output string) error {
	srcBase := filepath.Join("internal", "modules", name)
	oldImportRoot := modPath + "/internal/modules/" + name
	newImportRoot := moduleName + "/internal/modules/" + name

	return filepath.Walk(srcBase, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refuse to copy non-regular file %s", path)
		}

		rel, err := filepath.Rel(srcBase, path)
		if err != nil {
			return err
		}

		dst := filepath.Join(output, "internal", "modules", name, rel)

		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		if strings.HasSuffix(path, ".go") {
			content, err = rewriteModuleImports(path, content, oldImportRoot, newImportRoot)
			if err != nil {
				return err
			}
		}
		return writeFileExclusive(dst, content, info.Mode().Perm())
	})
}

func rewriteModuleImports(path string, content []byte, oldRoot, newRoot string) ([]byte, error) {
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, path, content, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	changed := false
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("parse import in %s: %w", path, err)
		}
		if importPath != oldRoot && !strings.HasPrefix(importPath, oldRoot+"/") {
			continue
		}
		spec.Path.Value = strconv.Quote(newRoot + strings.TrimPrefix(importPath, oldRoot))
		changed = true
	}
	if !changed {
		return content, nil
	}

	var rewritten bytes.Buffer
	if err := format.Node(&rewritten, fileSet, file); err != nil {
		return nil, fmt.Errorf("format rewritten file %s: %w", path, err)
	}
	return rewritten.Bytes(), nil
}

// moduleProto is one of the decoupled module's proto files, with its
// go_package moved to the new module path.
type moduleProto struct {
	path    string // relative to proto/
	content []byte
	mode    os.FileMode
}

// moduleProtos returns the proto files under proto/ whose go_package is in
// the module at internal/modules/<dir>, or in one of its packages, so that
// fw generate proto can regenerate the module's code in the new project. A
// project without proto/ has none.
func moduleProtos(dir, modPath, newModPath string) ([]moduleProto, error) {
	if err := validateLocalDirectoryPath("proto"); err != nil {
		return nil, err
	}
	oldRoot := modPath + "/internal/modules/" + dir
	newRoot := newModPath + "/internal/modules/" + dir
	var protos []moduleProto
	err := filepath.WalkDir("proto", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(path) != ".proto" {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("refuse to copy non-regular proto file %s", path)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		match := goPackagePattern.FindSubmatchIndex(content)
		if match == nil {
			return nil
		}
		importPath := string(content[match[2]:match[3]])
		if importPath != oldRoot && !strings.HasPrefix(importPath, oldRoot+"/") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel("proto", path)
		if err != nil {
			return err
		}
		protos = append(protos, moduleProto{
			path:    relative,
			content: slices.Concat(content[:match[2]], []byte(newRoot+strings.TrimPrefix(importPath, oldRoot)), content[match[3]:]),
			mode:    info.Mode().Perm(),
		})
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return protos, err
}

// --- Templates ---

var decoupleDockerfileTmpl = `# syntax=docker/dockerfile:1

FROM golang:{{ .GoVersion }}-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /bin/{{ .Kebab }} ./cmd/

FROM alpine:3.20
WORKDIR /app
COPY --from=builder /bin/{{ .Kebab }} /bin/{{ .Kebab }}
EXPOSE {{ .ExposedPort }}
ENTRYPOINT ["/bin/{{ .Kebab }}"]
`

var clientHTTPTmpl = `package {{ .DepName }}

import (
	{{- if .Methods }}
	"context"
	{{- end }}
	"net/http"
)

// {{ .DepPascal }}Service is the interface for calling the {{ .DepName }} service remotely.
// The methods below were detected as dependencies of the decoupled module.
type {{ .DepPascal }}Service interface {
{{- range .Methods }}
	{{ . }}(ctx context.Context) error // TODO: update signature to match your needs
{{- end }}
}

// HTTPClient implements {{ .DepPascal }}Service over HTTP.
type HTTPClient struct {
	BaseURL string
	client  *http.Client
}

// New creates a new HTTPClient targeting the given base URL.
// Example: New("http://user-service:8080")
func New(baseURL string) *HTTPClient {
	return &HTTPClient{BaseURL: baseURL, client: &http.Client{}}
}
{{ range .Methods }}
// {{ . }} TODO: implement HTTP call to the {{ $.DepName }} service.
func (c *HTTPClient) {{ . }}(ctx context.Context) error {
	panic("not implemented: HTTPClient.{{ . }}")
}
{{ end }}`

var clientGRPCTmpl = `package {{ .DepName }}

import (
	{{- if .Methods }}
	"context"
	{{- end }}
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// {{ .DepPascal }}Service is the interface for calling the {{ .DepName }} service remotely.
// The methods below were detected as dependencies of the decoupled module.
type {{ .DepPascal }}Service interface {
{{- range .Methods }}
	{{ . }}(ctx context.Context) error // TODO: update signature to match your proto definition
{{- end }}
}

// GRPCClient implements {{ .DepPascal }}Service over gRPC.
type GRPCClient struct {
	conn *grpc.ClientConn
}

// New creates a GRPCClient connected with caller-provided transport credentials.
// GRPCClient owns the connection; callers must call Close when finished.
func New(addr string, transportCredentials credentials.TransportCredentials, options ...grpc.DialOption) (*GRPCClient, error) {
	if transportCredentials == nil {
		return nil, errors.New("gRPC transport credentials are required")
	}
	dialOptions := make([]grpc.DialOption, 0, len(options)+1)
	dialOptions = append(dialOptions, grpc.WithTransportCredentials(transportCredentials))
	dialOptions = append(dialOptions, options...)
	conn, err := grpc.NewClient(addr, dialOptions...)
	if err != nil {
		return nil, err
	}
	return &GRPCClient{conn: conn}, nil
}

// Close releases the client connection.
func (c *GRPCClient) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}
{{ range .Methods }}
// {{ . }} TODO: implement gRPC call to the {{ $.DepName }} service.
func (c *GRPCClient) {{ . }}(ctx context.Context) error {
	panic("not implemented: GRPCClient.{{ . }}")
}
{{ end }}`
