package generator

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// AddTransport adds a transport to a module that exists: an HTTP handler for
// the project's router, or a proto file, its Go code and a gRPC handler. It
// checks the new files together with the module's own before it writes any,
// and prints what it did to w.
func AddTransport(w io.Writer, name, modPath string, config ModuleConfig) (err error) {
	if _, err := parseName(name); err != nil {
		return err
	}
	if err := validateModulePath(modPath); err != nil {
		return err
	}
	var router string
	switch config.Transport {
	case ModuleTransportHTTP:
		if router, err = ResolveRouter(".", config.Router); err != nil {
			return err
		}
	case ModuleTransportGRPC:
	default:
		return fmt.Errorf("unsupported transport %q: use http or grpc", config.Transport)
	}
	n, err := existingModule(name)
	if err != nil {
		return err
	}
	existing, err := readModuleFiles(n)
	if err != nil {
		return err
	}
	if err := checkTransportAbsent(n, existing, config.Transport); err != nil {
		return err
	}
	if err := checkTransportNeeds(n, existing); err != nil {
		return err
	}
	if config.Transport == ModuleTransportGRPC {
		if err := checkProtoTools(); err != nil {
			return err
		}
	}

	data := moduleData{names: n, ModulePath: modPath, Transport: config.Transport, Router: router}
	files, err := renderModuleFiles(data, []moduleTemplate{transportTemplate(config.Transport, router)})
	if err != nil {
		return err
	}
	for _, file := range files {
		if _, err := os.Lstat(file.path); err == nil {
			return fmt.Errorf("can't add %s to module %q: %s already exists", transportLabel(config.Transport), n.Kebab, file.path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect %s: %w", file.path, err)
		}
	}
	if err := checkGenerated(append(existing, files...)); err != nil {
		return fmt.Errorf("can't add %s to module %q: %w", transportLabel(config.Transport), n.Kebab, err)
	}
	var proto renderedFile
	protoFile, _ := protoPaths(n)
	if config.Transport == ModuleTransportGRPC {
		if proto, err = renderProto(n, protoFile, protoData{names: n, ModulePath: modPath}); err != nil {
			return err
		}
	}

	if err := writeRendered(w, files); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		for _, file := range files {
			if removeErr := os.Remove(file.path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("remove incomplete file %s: %w", file.path, removeErr))
			}
		}
	}()
	if config.Transport == ModuleTransportGRPC {
		if err = writeProto(w, proto, modPath); err != nil {
			return err
		}
		requireGRPCTransport(w)
		fmt.Fprintf(w, "\nModule %q now serves gRPC as %s.v1.%sService\n", n.Kebab, n.Package, n.Pascal)
		fmt.Fprintf(w, "Ensure cmd/main.go configures a github.com/charlesonunze/fw/transport/grpc transport.\n")
		fmt.Fprintf(w, "Run 'go mod tidy' to add the generated gRPC dependencies.\n\n")
		return nil
	}
	fmt.Fprintf(w, "\nModule %q now serves HTTP at /%s\n\n", n.Kebab, n.Kebab)
	return nil
}

func transportLabel(transport string) string {
	if transport == ModuleTransportGRPC {
		return "gRPC"
	}
	return "HTTP"
}

// readModuleFiles reads a module's Go files, its tests included.
func readModuleFiles(n names) ([]renderedFile, error) {
	dir := moduleDir(n)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read module %s: %w", dir, err)
	}
	var files []renderedFile
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".go" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("refuse to read non-regular Go file %s", path)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		files = append(files, renderedFile{path: path, content: content})
	}
	return files, nil
}

// checkTransportAbsent refuses a module that already has the transport: a
// file of its package declares the method the transport calls.
func checkTransportAbsent(n names, files []renderedFile, transport string) error {
	method := "RegisterRoutes"
	if transport == ModuleTransportGRPC {
		method = "RegisterGRPC"
	}
	return eachModuleFile(n, files, func(path string, file *ast.File) error {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && fn.Name.Name == method {
				return fmt.Errorf("module %q already has %s: %s declares %s", n.Kebab, transportLabel(transport), path, method)
			}
		}
		return nil
	})
}

// checkTransportNeeds refuses a module that lacks what a transport file
// uses, and says what to add: a Module struct with service and logger
// fields, a Service interface with Create and GetByID, and ErrNotFound.
// Everything else about the module is up to its author. A module made by
// fw v0.5 lacks the logger field.
func checkTransportNeeds(n names, files []renderedFile) error {
	var modulePath, servicePath string
	fields, methods, declared := map[string]bool{}, map[string]bool{}, map[string]bool{}
	embedsLocal := false
	err := eachModuleFile(n, files, func(filePath string, file *ast.File) error {
		for _, name := range packageDeclarations(file) {
			declared[name] = true
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				typeSpec := spec.(*ast.TypeSpec)
				switch typ := typeSpec.Type.(type) {
				case *ast.StructType:
					if typeSpec.Name.Name != "Module" {
						continue
					}
					modulePath = filePath
					for _, field := range typ.Fields.List {
						for _, ident := range field.Names {
							fields[ident.Name] = true
						}
					}
				case *ast.InterfaceType:
					if typeSpec.Name.Name != "Service" {
						continue
					}
					servicePath = filePath
					for _, method := range typ.Methods.List {
						for _, ident := range method.Names {
							methods[ident.Name] = true
						}
						// An embedded interface of the package's own may supply
						// the methods.
						if _, local := method.Type.(*ast.Ident); local && len(method.Names) == 0 {
							embedsLocal = true
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if modulePath == "" {
		return fmt.Errorf("module %q declares no Module struct, which the new file adds methods to", n.Kebab)
	}
	for _, field := range []struct{ name, declaration, assignment string }{
		{"service", "service Service", "m.service = NewService(...)"},
		{"logger", "logger *slog.Logger", "m.logger = deps.Logger"},
	} {
		if !fields[field.name] {
			return fmt.Errorf(
				"module %q has no %s field, which the new file uses: add %q to the Module struct in %s and set it in Register with %q, as fw generate module does",
				n.Kebab, field.name, field.declaration, modulePath, field.assignment,
			)
		}
	}
	if servicePath == "" {
		return fmt.Errorf("module %q declares no Service interface, which the new file calls: add one with Create and GetByID, as fw generate module does", n.Kebab)
	}
	for _, method := range []string{"Create", "GetByID"} {
		if !methods[method] && !embedsLocal {
			return fmt.Errorf("module %q has no %s method in its Service interface in %s, which the new file calls", n.Kebab, method, servicePath)
		}
	}
	if !declared["ErrNotFound"] {
		return fmt.Errorf("module %q declares no ErrNotFound, which the new file checks for: add var ErrNotFound = errors.New(%q)", n.Kebab, n.Kebab+" not found")
	}
	return nil
}

// eachModuleFile parses the files of a module's own package, skipping
// external tests, and calls fn for each.
func eachModuleFile(n names, files []renderedFile, fn func(path string, file *ast.File) error) error {
	for _, rendered := range files {
		file, err := parser.ParseFile(token.NewFileSet(), rendered.path, rendered.content, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rendered.path, err)
		}
		if file.Name.Name != n.Package || strings.HasSuffix(rendered.path, "_test.go") {
			continue
		}
		if err := fn(rendered.path, file); err != nil {
			return err
		}
	}
	return nil
}
