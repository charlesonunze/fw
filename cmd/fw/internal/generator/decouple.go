package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"io"
	"io/fs"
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
// project at modPath. It works out every Go file before it writes any, and
// prints to w what it did and what's left to do.
func DecoupleModule(w io.Writer, name, modPath string, cfg DecoupleConfig) error {
	p := &decoupledProject{DecoupleConfig: cfg, source: modPath}
	if err := p.resolve(name); err != nil {
		return err
	}
	if err := p.plan(); err != nil {
		return err
	}
	if err := p.write(w); err != nil {
		return err
	}
	p.report(w)
	return nil
}

// decoupledProject is the project that fw dec makes of a module. Its files'
// paths are relative to Output.
type decoupledProject struct {
	DecoupleConfig
	source    string // the module path of the project that has the module
	module    names
	goVersion string

	copied    []*projectFile // the module's Go files, with their imports moved
	assets    []string       // the paths of its other files
	protos    []*projectFile // its proto files, with their go_package moved
	standIns  []standIn      // for the modules it imports
	skipped   []string       // why the others of those have none
	generated []*projectFile // cmd/main.go and the modules file
}

// resolve finds the module that name refers to, and fills in the router and
// the output directory. It refuses what fw can't decouple.
func (p *decoupledProject) resolve(name string) (err error) {
	if err := p.Check(); err != nil {
		return err
	}
	if p.ModulePath == "" {
		return errors.New("the new service's module path is required: pass --module")
	}
	if err := validateModulePath(p.ModulePath); err != nil {
		return err
	}
	if p.Transport == ModuleTransportGRPC {
		p.Router = "" // it has none
	} else if p.Router, err = ResolveRouter(".", p.Router); err != nil {
		return err
	}
	if p.LocalFW != "" {
		if err := checkLocalFW(p.LocalFW, p.Router); err != nil {
			return err
		}
	}

	m, err := existingModule(name)
	if err != nil {
		return err
	}
	if err := checkServable(m, name, p.Transport, p.Router); err != nil {
		return err
	}
	p.module = m.names
	if p.Output == "" {
		p.Output = filepath.Join("microservices", m.Kebab)
	}
	return validateOutputPath(p.Output, moduleDir(m.Dir))
}

// plan works out the project's Go files and proto files in memory. The module
// keeps its directory, and each module that it imports becomes a stand-in,
// which keeps that module's contract and calls its service remotely.
func (p *decoupledProject) plan() error {
	files, assets, err := readTree(moduleDir(p.module.Dir))
	if err != nil {
		return err
	}
	deps, err := detectDeps(files, p.source, p.module.Dir)
	if err != nil {
		return err
	}
	p.assets = assets
	p.standIns, p.skipped = standInsFor(deps, p.module.Package, p.Transport)
	for _, file := range files {
		moved, err := p.moveImports(file)
		if err != nil {
			return err
		}
		p.copied = append(p.copied, moved)
	}
	if p.protos, err = moduleProtos(p.module.Dir, p.source, p.ModulePath); err != nil {
		return fmt.Errorf("find the module's proto files: %w", err)
	}
	if p.goVersion, err = readGoVersion("go.mod"); err != nil {
		return err
	}

	// The project starts with the files of fw new: the same cmd/main.go, and
	// a modules file that lists the module and its stand-ins.
	main, err := render(filepath.Join("cmd", "main.go"), projectMainTmpl, projectData{
		ModulePath: p.ModulePath,
		Router:     p.Router,
		Transport:  p.Transport,
		Port:       p.Port,
	})
	if err != nil {
		return err
	}
	listed := []names{p.module}
	for _, s := range p.standIns {
		listed = append(listed, s.names)
	}
	modules := &projectFile{path: modulesFile, content: []byte(modulesFileContent)}
	for _, n := range listed {
		modules.content, err = addToModulesFile(modules.content, moduleImportPath(p.ModulePath, n.Dir), n.Package)
		if err != nil {
			return fmt.Errorf("list %s in %s: %w", n.Dir, modulesFile, err)
		}
	}
	p.generated = []*projectFile{main, modules}
	return nil
}

// write creates the project, or nothing if a step fails.
func (p *decoupledProject) write(w io.Writer) (err error) {
	if err := createGeneratedDir(p.Output); err != nil {
		return err
	}
	defer cleanupGeneratedDir(p.Output, &err)

	for _, file := range p.copied {
		if err := file.write(p.Output); err != nil {
			return err
		}
	}
	for _, path := range p.assets {
		if err := copyFile(path, p.Output); err != nil {
			return err
		}
	}
	dir := moduleDir(p.module.Dir)
	fmt.Fprintf(w, "  copy   %s → %s\n", dir, filepath.Join(p.Output, dir))
	for _, proto := range p.protos {
		if err := proto.write(p.Output); err != nil {
			return err
		}
		fmt.Fprintf(w, "  copy   %s\n", proto.path)
	}
	for _, reason := range p.skipped {
		fmt.Fprintf(w, "  warn   %s\n", reason)
	}
	for _, s := range p.standIns {
		if err := createFiles(w, p.Output, s.files...); err != nil {
			return err
		}
	}
	if err := createFiles(w, p.Output, p.generated...); err != nil {
		return err
	}
	if err := writeDevelopmentFiles(w, p.Output); err != nil {
		return err
	}
	if p.Router != "" {
		if err := writeRouterMetadata(p.Output, p.Router); err != nil {
			return err
		}
	}
	if err := createFiles(w, p.Output, newGoMod(p.ModulePath, p.goVersion)); err != nil {
		return err
	}
	if err := requireFW(w, p.Output, p.Router, p.LocalFW); err != nil {
		return err
	}
	return writeDockerFiles(w, p.Output, strings.TrimPrefix(p.Port, ":"))
}

// report prints the lines that won't compile yet, and the steps that are
// left.
func (p *decoupledProject) report(w io.Writer) {
	fmt.Fprintf(w, "\nModule %q scaffolded → %s\n\n", p.module.Kebab, p.Output)
	imports, missing := p.sourceImports(), p.missingUses()
	if len(imports) > 0 {
		fmt.Fprintln(w, "  warn   copied Go files still import source-project packages:")
		p.printLines(w, imports)
		fmt.Fprintln(w, "         These imports were not migrated. Wire shared dependencies or remote clients explicitly.")
		fmt.Fprintln(w, "         A replace directive does not bypass Go's internal-package visibility rules.")
		fmt.Fprintln(w)
	}
	if len(missing) > 0 {
		fmt.Fprintln(w, "  warn   copied Go files use what the stand-ins don't declare:")
		p.printLines(w, missing)
		fmt.Fprintln(w, "         A stand-in copies only Service, the types it mentions and the exported errors.")
		fmt.Fprintln(w)
	}

	var steps []string
	for _, s := range p.standIns {
		steps = append(steps, fmt.Sprintf(
			"Write the calls to the %s service in %s, and set %s to its address.",
			s.display, filepath.Join(p.Output, s.clientFile()), s.envVar,
		))
	}
	if len(imports) > 0 {
		steps = append(steps, "Resolve the source-project imports listed above and wire application services.")
	}
	if len(missing) > 0 {
		steps = append(steps, "Add what the lines listed above use to the stand-ins, or change those lines.")
	}
	steps = append(steps, fmt.Sprintf("cd %s && go mod tidy && go build ./...", p.Output))
	fmt.Fprintf(w, "Next steps:\n\n")
	for i, step := range steps {
		fmt.Fprintf(w, "  %d. %s\n", i+1, step)
	}
	fmt.Fprintf(w, "\n  Run standalone:  fw dev\n")
	fmt.Fprintf(w, "  Build image:     docker build -t %s-service .\n\n", p.module.Kebab)
}

// brokenLine is a line of the project that won't compile yet, because of what
// it imports or uses.
type brokenLine struct {
	file string
	line int
	name string // an import path, or a use, such as user.NewMemoryRepository
}

func (p *decoupledProject) printLines(w io.Writer, lines []brokenLine) {
	for _, l := range lines {
		fmt.Fprintf(w, "         %s:%d: %s\n", filepath.Join(p.Output, l.file), l.line, l.name)
	}
}

// sourceImports finds the imports of packages that only the source project
// has, in the copied files, tests and files for other platforms included, and
// in the stand-ins, whose contract can use any package.
func (p *decoupledProject) sourceImports() []brokenLine {
	files := p.copied
	for _, s := range p.standIns {
		files = slices.Concat(files, s.files)
	}
	var found []brokenLine
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			path := importedPath(spec)
			if !underPath(path, p.source) {
				continue
			}
			// The project's own module path can be inside the source's.
			if _, ok := p.packageDir(path, p.ModulePath); !ok {
				found = append(found, brokenLine{file: file.path, line: file.line(spec.Pos()), name: path})
			}
		}
	}
	return found
}

// missingUses finds the uses, in the copied files, of what a stand-in doesn't
// declare.
func (p *decoupledProject) missingUses() []brokenLine {
	var found []brokenLine
	for _, file := range p.copied {
		imported := map[string]standIn{} // by the name that the file uses
		for _, spec := range file.syntax.Imports {
			for _, s := range p.standIns {
				if importedPath(spec) != moduleImportPath(p.ModulePath, s.Dir) {
					continue
				}
				if spec.Name != nil {
					imported[spec.Name.Name] = s
				} else {
					imported[s.Package] = s
				}
			}
		}
		ast.Inspect(file.syntax, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			// A variable named like a package has an object.
			qualifier, ok := selector.X.(*ast.Ident)
			if !ok || qualifier.Obj != nil {
				return true
			}
			if s, ok := imported[qualifier.Name]; ok && !declares(s.files, selector.Sel.Name) {
				found = append(found, brokenLine{
					file: file.path,
					line: file.line(selector.Pos()),
					name: qualifier.Name + "." + selector.Sel.Name,
				})
			}
			return true
		})
	}
	return found
}

// packageDir returns the directory in internal/modules of the package that
// importPath names in the project at modPath, if the new project has it too:
// one of the module's own packages, or a stand-in.
func (p *decoupledProject) packageDir(importPath, modPath string) (string, bool) {
	dir, ok := strings.CutPrefix(importPath, moduleImportPath(modPath, ""))
	return dir, ok && (underPath(dir, p.module.Dir) ||
		slices.ContainsFunc(p.standIns, func(s standIn) bool { return s.Dir == dir }))
}

// moveImports returns file with each import of a package that the new project
// has too changed to that project's module path. The others stay.
func (p *decoupledProject) moveImports(file *projectFile) (*projectFile, error) {
	changed := false
	for _, spec := range file.syntax.Imports {
		if dir, ok := p.packageDir(importedPath(spec), p.source); ok {
			spec.Path.Value = strconv.Quote(moduleImportPath(p.ModulePath, dir))
			changed = true
		}
	}
	if !changed {
		return file, nil
	}
	var content bytes.Buffer
	if err := format.Node(&content, file.fset, file.syntax); err != nil {
		return nil, fmt.Errorf("format rewritten file %s: %w", file.path, err)
	}
	// Formatting sorts the imports, so their lines can change.
	moved, err := parseGo(file.path, content.Bytes())
	if err != nil {
		return nil, fmt.Errorf("parse rewritten file: %w", err)
	}
	moved.mode = file.mode
	return moved, nil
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
func takesTransport(file *projectFile, method *ast.FuncType, transport, router string) bool {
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

// detectDeps returns the modules whose package one of files imports, such as
// user for <modPath>/internal/modules/user. The files are those of the module
// in internal/modules/<own>. An import of only a module's subpackages, such
// as user/pb, doesn't make it one: that import stays an import of the source
// project.
func detectDeps(files []*projectFile, modPath, own string) ([]string, error) {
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
			if dep != own && !strings.Contains(dep, "/") {
				deps = append(deps, dep)
			}
		}
	}
	slices.Sort(deps)
	return slices.Compact(deps), nil
}

// moduleProtos returns the proto files under proto/ whose go_package is in
// the module at internal/modules/<dir>, or in one of its packages, with that
// moved to the new module path, so that fw gen proto can regenerate the
// module's code in the new project. A project without proto/ has none.
func moduleProtos(dir, modPath, newModPath string) ([]*projectFile, error) {
	protos, err := readProtos()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	oldRoot, newRoot := moduleImportPath(modPath, dir), moduleImportPath(newModPath, dir)
	var moved []*projectFile
	for _, proto := range protos {
		importPath := goPackagePath(proto.content)
		if !underPath(importPath, oldRoot) {
			continue
		}
		at := goPackagePattern.FindSubmatchIndex(proto.content)
		newPath := newRoot + strings.TrimPrefix(importPath, oldRoot)
		proto.content = slices.Concat(proto.content[:at[2]], []byte(newPath), proto.content[at[3]:])
		moved = append(moved, proto)
	}
	return moved, nil
}
