package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/version"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	GoVersion   string // the source project's, e.g. "1.26.9"
}

// DecoupleConfig says what fw dec generates.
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
	m, err := existingModule(name)
	if err != nil {
		return err
	}
	if err := checkServable(m, name, transport, router); err != nil {
		return err
	}
	n := m.names

	// 2. Guard output path
	if output == "" {
		output = filepath.Join("microservices", n.Kebab)
	}
	sourceDir := moduleDir(n)
	if err := validateOutputPath(output, sourceDir); err != nil {
		return err
	}

	// 3. Find the modules it imports, and read a stand-in for each, which
	// keeps the module's contract and calls its service remotely.
	deps, err := detectDeps(n.Dir, modPath)
	if err != nil {
		return fmt.Errorf("failed to detect dependencies: %w", err)
	}
	standIns, skipped := standInsFor(deps, n.Package, transport)
	standInDirs := make([]string, 0, len(standIns))
	for _, s := range standIns {
		standInDirs = append(standInDirs, s.Dir)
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
	// proto files to proto/, rewriting its imports and their go_package. Its
	// imports of the modules it uses now name their stand-ins.
	fmt.Fprintf(w, "  copy   internal/modules/%s → %s\n", n.Dir, filepath.Join(output, "internal", "modules", n.Dir))
	if err = restructureModule(n.Dir, modPath, data.ModuleName, output, standInDirs); err != nil {
		return fmt.Errorf("failed to restructure module: %w", err)
	}
	for _, proto := range protos {
		path := filepath.Join("proto", proto.path)
		fmt.Fprintf(w, "  copy   %s\n", path)
		if err = writeFileExclusive(filepath.Join(output, path), proto.content, proto.mode); err != nil {
			return err
		}
	}

	// 5. Write the stand-ins.
	for _, reason := range skipped {
		fmt.Fprintf(w, "  warn   %s\n", reason)
	}
	for _, s := range standIns {
		for _, file := range s.files {
			fmt.Fprintf(w, "  create %s\n", file.path)
			if err := writeFileExclusive(filepath.Join(output, file.path), file.content, 0o644); err != nil {
				return err
			}
		}
	}

	// 6. Write the files a fw new project starts with: the same cmd/main.go,
	// and a modules file that lists the module and its stand-ins.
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
	for _, s := range standIns {
		modules, err = addToModulesFile(modules, data.ModuleName+"/internal/modules/"+s.Dir, s.Package)
		if err != nil {
			return fmt.Errorf("list the %s stand-in in %s: %w", s.Dir, modulesFile, err)
		}
	}
	fmt.Fprintf(w, "  create %s\n", modulesFile)
	if err = writeFileExclusive(filepath.Join(output, modulesFile), modules, 0o644); err != nil {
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
	if err = writeDockerFiles(w, output, data.ExposedPort); err != nil {
		return err
	}

	imports, err := findSourceImports(filepath.Join(output, "internal"), modPath)
	if err != nil {
		return fmt.Errorf("inspect copied imports: %w", err)
	}
	missing, err := findMissingUses(filepath.Join(output, "internal", "modules", n.Dir), data.ModuleName, standIns)
	if err != nil {
		return fmt.Errorf("inspect what the module uses of its stand-ins: %w", err)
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
	if len(missing) > 0 {
		fmt.Fprintln(w, "  warn   copied Go files use what the stand-ins don't declare:")
		for _, use := range missing {
			fmt.Fprintf(w, "         %s:%d: %s\n", use.file, use.line, use.name)
		}
		fmt.Fprintln(w, "         A stand-in copies only Service, the types it mentions and the exported errors.")
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "Next steps:\n\n")
	step := 1
	for _, s := range standIns {
		fmt.Fprintf(w, "  %d. Write the calls to the %s service in %s, and set %s to its address.\n", step, s.display, filepath.Join(output, s.clientFile()), s.envVar)
		step++
	}
	if len(imports) > 0 {
		fmt.Fprintf(w, "  %d. Resolve the source-project imports listed above and wire application services.\n", step)
		step++
	}
	if len(missing) > 0 {
		fmt.Fprintf(w, "  %d. Add what the lines listed above use to the stand-ins, or change those lines.\n", step)
		step++
	}
	fmt.Fprintf(w, "  %d. cd %s && go mod tidy && go build ./...\n\n", step, output)
	fmt.Fprintf(w, "  Run standalone:  fw dev\n")
	fmt.Fprintf(w, "  Build image:     docker build -t %s-service .\n\n", n.Kebab)

	return nil
}

type sourceImport struct {
	file string
	line int
	path string
}

// findSourceImports finds the copied Go files' imports of the project at
// modPath, in tests and files for other platforms too.
func findSourceImports(dir, modPath string) ([]sourceImport, error) {
	files, err := readGoTree(dir)
	if err != nil {
		return nil, err
	}
	var imports []sourceImport
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			if path := importedPath(spec); path == modPath || strings.HasPrefix(path, modPath+"/") {
				imports = append(imports, sourceImport{file: file.path, line: file.line(spec.Pos()), path: path})
			}
		}
	}
	return imports, nil
}

// checkServable refuses a module that a project of its own couldn't serve
// over transport. Its package needs the method that takes the router or the
// server, on any type, since Module can get it from a handler that it
// embeds. And its New has to be one that the project's modules file can call.
func checkServable(m *moduleSource, input, transport, router string) error {
	method := registerMethod(transport)
	served, created := false, false
	for file, function := range m.functions() {
		signature := function.Type
		switch {
		case function.Recv != nil && function.Name.Name == method:
			served = served || takesTransport(file, signature, transport, router)
		case function.Recv == nil && function.Name.Name == "New":
			created = signature.Params.NumFields() == 0 && signature.Results.NumFields() == 1
		}
	}
	if !served {
		contract := "fw" + router + ".Module"
		if transport == ModuleTransportGRPC {
			contract = "fwgrpc.Module"
		}
		return fmt.Errorf("module %q does not implement %s: add %s before decoupling with --transport %s", input, contract, method, transport)
	}
	if !created {
		return fmt.Errorf("module %q needs a New function that takes no arguments and returns only the module, because the new project calls %s.New()", input, m.Package)
	}
	return nil
}

// takesTransport reports whether a method in file takes what transport
// passes to a module: a chi.Router, a gin.IRouter or a *grpc.Server.
func takesTransport(file *sourceFile, method *ast.FuncType, transport, router string) bool {
	if method.Params.NumFields() != 1 || method.Results.NumFields() != 0 {
		return false
	}
	parameter := method.Params.List[0].Type
	path, name := "github.com/go-chi/chi/v5", "Router"
	switch {
	case transport == ModuleTransportGRPC:
		pointer, ok := parameter.(*ast.StarExpr)
		if !ok {
			return false
		}
		parameter = pointer.X
		path, name = "google.golang.org/grpc", "Server"
	case router == routerGin:
		path, name = "github.com/gin-gonic/gin", "IRouter"
	}
	selector, ok := parameter.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != name {
		return false
	}
	qualifier, ok := selector.X.(*ast.Ident)
	if !ok {
		return false
	}
	imported, err := file.importFor(qualifier.Name)
	return err == nil && imported.path == path
}

// detectDeps returns the modules whose package a Go file of the module in
// internal/modules/<name> imports, such as user for
// <modPath>/internal/modules/user. An import of only a module's
// subpackages, such as user/pb, doesn't make it one: that import stays an
// import of the source project.
func detectDeps(name, modPath string) ([]string, error) {
	files, err := readGoTree(filepath.Join("internal", "modules", name))
	if err != nil {
		return nil, err
	}
	var deps []string
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			path := importedPath(spec)
			dep, ok := strings.CutPrefix(path, modPath+"/internal/modules/")
			if !ok {
				continue
			}
			if err := module.CheckImportPath(path); err != nil {
				return nil, fmt.Errorf("invalid import %q in %s: %w", path, file.path, err)
			}
			if dep != name && !strings.Contains(dep, "/") {
				deps = append(deps, dep)
			}
		}
	}
	slices.Sort(deps)
	return slices.Compact(deps), nil
}

// detectGoVersion reads the go version from the current project's go.mod.
func detectGoVersion() (string, error) {
	return readGoVersion("go.mod")
}

// readGoVersion reads the go directive of the go.mod file at path.
func readGoVersion(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	file, err := modfile.Parse(path, data, nil)
	if err != nil {
		return "", fmt.Errorf("parse %s: %w", path, err)
	}
	if file.Go == nil {
		return "", fmt.Errorf("go directive not found in %s", path)
	}
	if !version.IsValid("go" + file.Go.Version) {
		return "", fmt.Errorf("invalid Go version %q in %s", file.Go.Version, path)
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
// service, internal/modules/<name>. It moves the imports of the module's own
// packages to the new module path, and the import of each module in
// standIns to that module's stand-in there. Imports of those modules'
// subpackages stay as they are.
func restructureModule(name, modPath, moduleName, output string, standIns []string) error {
	srcBase := filepath.Join("internal", "modules", name)
	ownRoot := modPath + "/internal/modules/" + name
	rewrite := func(importPath string) (string, bool) {
		if importPath == ownRoot || strings.HasPrefix(importPath, ownRoot+"/") {
			return moduleName + strings.TrimPrefix(importPath, modPath), true
		}
		for _, dep := range standIns {
			if importPath == modPath+"/internal/modules/"+dep {
				return moduleName + "/internal/modules/" + dep, true
			}
		}
		return "", false
	}

	return filepath.WalkDir(srcBase, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("refuse to copy non-regular file %s", path)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var content []byte
		if filepath.Ext(path) == ".go" {
			file, err := readGoFile(path, entry)
			if err != nil {
				return err
			}
			if content, err = rewriteImports(file, rewrite); err != nil {
				return err
			}
		} else if content, err = os.ReadFile(path); err != nil {
			return err
		}
		return writeFileExclusive(filepath.Join(output, path), content, info.Mode().Perm())
	})
}

// rewriteImports returns a Go file's source with each import moved for which
// rewrite returns a new path.
func rewriteImports(file *sourceFile, rewrite func(importPath string) (string, bool)) ([]byte, error) {
	changed := false
	for _, spec := range file.syntax.Imports {
		if path, ok := rewrite(importedPath(spec)); ok {
			spec.Path.Value = strconv.Quote(path)
			changed = true
		}
	}
	if !changed {
		return file.content, nil
	}
	var rewritten bytes.Buffer
	if err := format.Node(&rewritten, file.fset, file.syntax); err != nil {
		return nil, fmt.Errorf("format rewritten file %s: %w", file.path, err)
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
// fw gen proto can regenerate the module's code in the new project. A project
// without proto/ has none.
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
