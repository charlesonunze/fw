package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/module"
)

// DecoupleConfig says what fw dec generates.
type DecoupleConfig struct {
	ModulePath string // the new service's Go module path
	Output     string // its directory; empty means microservices/<name>
	Port       string // its listen address
	Transport  string // http or grpc
	Router     string // chi or gin, for HTTP; empty reads .fw.json
	LocalFW    string // a local fw checkout to build against, if any
}

// Check reports a port or a transport that DecoupleModule would refuse, so
// that the CLI can say so before it asks for the module path.
func (cfg DecoupleConfig) Check() error {
	if cfg.Transport != ModuleTransportHTTP && cfg.Transport != ModuleTransportGRPC {
		return fmt.Errorf("unsupported transport %q: use http or grpc", cfg.Transport)
	}
	return validatePort(cfg.Port)
}

// DecoupleModule generates a standalone project for the module name of the
// project at modPath.
func DecoupleModule(w io.Writer, name, modPath string, cfg DecoupleConfig) (err error) {
	if err := cfg.Check(); err != nil {
		return err
	}
	if cfg.ModulePath == "" {
		return errors.New("the new service's module path is required: pass --module")
	}
	if err := validateModulePath(cfg.ModulePath); err != nil {
		return err
	}
	var router string // none for gRPC
	if cfg.Transport == ModuleTransportHTTP {
		if router, err = ResolveRouter(".", cfg.Router); err != nil {
			return err
		}
	}
	if cfg.LocalFW != "" {
		if err := checkLocalFW(cfg.LocalFW, router); err != nil {
			return err
		}
	}

	// 1. Verify source module exists and supports the selected transport.
	m, err := existingModule(name)
	if err != nil {
		return err
	}
	if err := checkServable(m, name, cfg.Transport, router); err != nil {
		return err
	}
	n := m.names

	// 2. Guard output path
	output := cfg.Output
	if output == "" {
		output = filepath.Join("microservices", n.Kebab)
	}
	if err := validateOutputPath(output, moduleDir(n.Dir)); err != nil {
		return err
	}

	// 3. Find the modules it imports, and read a stand-in for each, which
	// keeps the module's contract and calls its service remotely.
	deps, err := detectDeps(n.Dir, modPath)
	if err != nil {
		return fmt.Errorf("find the modules it imports: %w", err)
	}
	standIns, skipped := standInsFor(deps, n.Package, cfg.Transport)
	standInDirs := make([]string, 0, len(standIns))
	for _, s := range standIns {
		standInDirs = append(standInDirs, s.Dir)
	}
	goVersion, err := readGoVersion("go.mod")
	if err != nil {
		return err
	}
	protos, err := moduleProtos(n.Dir, modPath, cfg.ModulePath)
	if err != nil {
		return fmt.Errorf("find the module's proto files: %w", err)
	}

	// 4. Render the files a fw new project starts with: the same cmd/main.go,
	// and a modules file that lists the module and its stand-ins.
	main, err := render(filepath.Join("cmd", "main.go"), projectMainTmpl, projectData{
		ModulePath: cfg.ModulePath,
		Router:     router,
		Transport:  cfg.Transport,
		Port:       cfg.Port,
	})
	if err != nil {
		return err
	}
	modules := renderedFile{path: modulesFile, content: []byte(modulesFileContent)}
	listed := []names{n}
	for _, s := range standIns {
		listed = append(listed, s.names)
	}
	for _, each := range listed {
		modules.content, err = addToModulesFile(modules.content, moduleImportPath(cfg.ModulePath, each.Dir), each.Package)
		if err != nil {
			return fmt.Errorf("list %s in %s: %w", each.Dir, modulesFile, err)
		}
	}

	if err := createGeneratedDir(output); err != nil {
		return err
	}
	defer cleanupGeneratedDir(output, &err)

	// 5. Copy the module to the same directory of the new project, and its
	// proto files to proto/, rewriting its imports and their go_package. Its
	// imports of the modules it uses now name their stand-ins.
	fmt.Fprintf(w, "  copy   internal/modules/%s → %s\n", n.Dir, filepath.Join(output, moduleDir(n.Dir)))
	if err := restructureModule(n.Dir, modPath, cfg.ModulePath, output, standInDirs); err != nil {
		return fmt.Errorf("copy the module: %w", err)
	}
	for _, proto := range protos {
		path := filepath.Join("proto", proto.path)
		fmt.Fprintf(w, "  copy   %s\n", path)
		if err := writeFileExclusive(filepath.Join(output, path), proto.content, proto.mode); err != nil {
			return err
		}
	}

	// 6. Write the stand-ins and the project's own files.
	for _, reason := range skipped {
		fmt.Fprintf(w, "  warn   %s\n", reason)
	}
	for _, s := range standIns {
		if err := createFiles(w, output, s.files...); err != nil {
			return err
		}
	}
	if err := createFiles(w, output, main, modules); err != nil {
		return err
	}
	if err := writeDevelopmentFiles(w, output); err != nil {
		return err
	}
	if router != "" {
		if err := writeRouterMetadata(output, router); err != nil {
			return err
		}
	}
	if err := createFiles(w, output, newGoMod(cfg.ModulePath, goVersion)); err != nil {
		return err
	}
	if err := requireFW(w, output, router, cfg.LocalFW); err != nil {
		return err
	}
	if err := writeDockerFiles(w, output, strings.TrimPrefix(cfg.Port, ":")); err != nil {
		return err
	}

	imports, err := findSourceImports(filepath.Join(output, "internal"), modPath)
	if err != nil {
		return fmt.Errorf("inspect copied imports: %w", err)
	}
	missing, err := findMissingUses(filepath.Join(output, moduleDir(n.Dir)), cfg.ModulePath, standIns)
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
	files, err := readGoTree(moduleDir(name))
	if err != nil {
		return nil, err
	}
	var deps []string
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			path := importedPath(spec)
			dep, ok := strings.CutPrefix(path, moduleImportPath(modPath, ""))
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

// restructureModule copies a module to the same directory of the standalone
// service, internal/modules/<name>. It moves the imports of the module's own
// packages to the new module path, and the import of each module in
// standIns to that module's stand-in there. Imports of those modules'
// subpackages stay as they are.
func restructureModule(name, modPath, moduleName, output string, standIns []string) error {
	ownRoot := moduleImportPath(modPath, name)
	rewrite := func(importPath string) (string, bool) {
		if importPath == ownRoot || strings.HasPrefix(importPath, ownRoot+"/") {
			return moduleName + strings.TrimPrefix(importPath, modPath), true
		}
		for _, dep := range standIns {
			if importPath == moduleImportPath(modPath, dep) {
				return moduleImportPath(moduleName, dep), true
			}
		}
		return "", false
	}

	return filepath.WalkDir(moduleDir(name), func(path string, entry fs.DirEntry, err error) error {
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
	oldRoot := moduleImportPath(modPath, dir)
	newRoot := moduleImportPath(newModPath, dir)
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
