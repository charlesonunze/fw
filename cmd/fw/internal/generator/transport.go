package generator

import (
	"errors"
	"fmt"
	"go/ast"
	"io"
	"os"
	"slices"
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
	m, err := existingModule(name)
	if err != nil {
		return err
	}
	if err := checkTransportAbsent(m, config.Transport); err != nil {
		return err
	}
	if err := checkTransportNeeds(m); err != nil {
		return err
	}
	tests, err := readGoDir(moduleDir(m.names), true)
	if err != nil {
		return err
	}
	if config.Transport == ModuleTransportGRPC {
		if err := checkProtoTools(); err != nil {
			return err
		}
	}

	n := m.names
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
	var existing []renderedFile
	for _, file := range slices.Concat(m.files, tests) {
		existing = append(existing, renderedFile{path: file.path, content: file.content})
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

// registerMethod returns the name of the method that serves a module over
// transport.
func registerMethod(transport string) string {
	if transport == ModuleTransportGRPC {
		return "RegisterGRPC"
	}
	return "RegisterRoutes"
}

// checkTransportAbsent refuses a module that already has the transport. Any
// type of its package may declare the method, since Module can get it from a
// handler that it embeds.
func checkTransportAbsent(m *moduleSource, transport string) error {
	method := registerMethod(transport)
	for file, function := range m.functions() {
		if function.Recv != nil && function.Name.Name == method {
			return fmt.Errorf("module %q already has %s: %s declares %s", m.Kebab, transportLabel(transport), file.path, method)
		}
	}
	return nil
}

// checkTransportNeeds refuses a module that lacks what a transport file
// uses, and says what to add: a Module struct with service and logger
// fields, a Service interface with Create and GetByID, and ErrNotFound.
// Everything else about the module is up to its author. A module made by
// fw v0.5 lacks the logger field.
func checkTransportNeeds(m *moduleSource) error {
	module, ok := m.types["Module"]
	var structure *ast.StructType
	if ok {
		structure, _ = module.spec.Type.(*ast.StructType)
	}
	if structure == nil {
		return fmt.Errorf("module %q declares no Module struct, which the new file adds methods to", m.Kebab)
	}
	for _, field := range []struct{ name, declaration, assignment string }{
		{"service", "service Service", "m.service = NewService(...)"},
		{"logger", "logger *slog.Logger", "m.logger = deps.Logger"},
	} {
		if !hasField(structure.Fields, field.name) {
			return fmt.Errorf(
				"module %q has no %s field, which the new file uses: add %q to the Module struct in %s and set it in Register with %q, as fw gen module does",
				m.Kebab, field.name, field.declaration, module.file.path, field.assignment,
			)
		}
	}

	service, ok := m.interfaceNamed("Service")
	if !ok {
		return fmt.Errorf("module %q declares no Service interface, which the new file calls: add one with Create and GetByID, as fw gen module does", m.Kebab)
	}
	// An embedded interface of the package's own may supply the methods.
	embedsLocal := slices.ContainsFunc(service.Methods.List, func(field *ast.Field) bool {
		_, local := field.Type.(*ast.Ident)
		return local && len(field.Names) == 0
	})
	for _, method := range []string{"Create", "GetByID"} {
		if !embedsLocal && !hasField(service.Methods, method) {
			return fmt.Errorf("module %q has no %s method in its Service interface in %s, which the new file calls", m.Kebab, method, m.types["Service"].file.path)
		}
	}

	if !slices.ContainsFunc(m.files, func(file *sourceFile) bool {
		return slices.Contains(packageDeclarations(file.syntax), "ErrNotFound")
	}) {
		return fmt.Errorf("module %q declares no ErrNotFound, which the new file checks for: add var ErrNotFound = errors.New(%q)", m.Kebab, m.Kebab+" not found")
	}
	return nil
}

// hasField reports whether fields declares name.
func hasField(fields *ast.FieldList, name string) bool {
	return slices.ContainsFunc(fields.List, func(field *ast.Field) bool {
		return slices.ContainsFunc(field.Names, func(ident *ast.Ident) bool { return ident.Name == name })
	})
}
