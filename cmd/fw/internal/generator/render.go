package generator

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	"golang.org/x/mod/module"
)

// The kinds of package fw generates, named after their parent directories.
const (
	kindModule  = "module"
	kindService = "service"
)

// renderedFile is a generated file held in memory until every check passes.
type renderedFile struct {
	path    string
	content []byte
}

// render executes tmpl with data. Go source is formatted, which also proves
// that it parses.
func render(path, tmpl string, data any) (renderedFile, error) {
	t, err := template.New(filepath.Base(path)).Parse(tmpl)
	if err != nil {
		return renderedFile{}, fmt.Errorf("parse template for %s: %w", path, err)
	}
	var content bytes.Buffer
	if err := t.Execute(&content, data); err != nil {
		return renderedFile{}, fmt.Errorf("render template for %s: %w", path, err)
	}
	if filepath.Ext(path) != ".go" {
		return renderedFile{path: path, content: content.Bytes()}, nil
	}
	formatted, err := format.Source(content.Bytes())
	if err != nil {
		return renderedFile{}, fmt.Errorf("format generated %s: %w", path, err)
	}
	return renderedFile{path: path, content: formatted}, nil
}

// fileTemplate is a template for one file of a package, and what the file's
// name has after the package's, such as _service.go.
type fileTemplate struct {
	suffix string
	tmpl   string
}

// renderAll renders each template with data. A file's path is prefix, such
// as internal/modules/user/user, and the template's suffix.
func renderAll(prefix string, templates []fileTemplate, data any) ([]renderedFile, error) {
	files := make([]renderedFile, 0, len(templates))
	for _, t := range templates {
		file, err := render(prefix+t.suffix, t.tmpl, data)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// templateData fills the templates of modules, services and proto files.
type templateData struct {
	names
	ModulePath string // the project's, such as github.com/you/myapp
}

// checkNewName rejects a name for a new module or service when Go couldn't
// import its package, or when the file that registers it couldn't import it
// beside its own names. Modules are registered in the modules file, and
// services in cmd/main.go. In a project without a modules file, both are
// registered in cmd/main.go, so a module and a service can't share a name.
func checkNewName(input string, n names, modPath, kind string) error {
	switch {
	case n.Package == "main" || n.Package == "init":
		return fmt.Errorf("invalid name %q: Go can't import a package named %s", input, n.Package)
	case types.Universe.Lookup(n.Package) != nil:
		return fmt.Errorf("invalid name %q: %s is predeclared in Go, and importing a package with that name would hide it", input, n.Package)
	case n.Package == "modules" || n.Package == "services":
		return fmt.Errorf("invalid name %q: it would create internal/%ss/%s", input, kind, n.Package)
	}
	importPath := modPath + "/internal/" + kind + "s/" + n.Package
	if err := module.CheckImportPath(importPath); err != nil {
		return fmt.Errorf("invalid name %q: Go won't import package %s: %w", input, n.Package, err)
	}

	existing, err := readModulesFile()
	if err != nil {
		return err
	}
	registeredIn := filepath.Join("cmd", "main.go")
	var reserved map[string]bool
	if kind == kindModule && existing != nil {
		registeredIn = modulesFile
		reserved, err = modulesFileNames(existing, importPath)
	} else {
		reserved, err = mainNames()
	}
	if err != nil {
		return err
	}
	if reserved[n.Package] {
		return fmt.Errorf("invalid name %q: %s already uses the name %s, so it couldn't import the %s", input, registeredIn, n.Package, kind)
	}
	if existing != nil {
		return nil
	}

	other := kindService
	if kind == kindService {
		other = kindModule
	}
	otherDir := filepath.Join("internal", other+"s", n.Package)
	return checkAbsent(otherDir, fmt.Errorf(
		"invalid name %q: %s %s already exists, and cmd/main.go can't import two packages named %s",
		input, other, otherDir, n.Package,
	))
}

// mainNames returns every name that a generated cmd/main.go imports or
// declares, for both routers, plus fwgrpc and grpc, which gRPC users add.
func mainNames() (map[string]bool, error) {
	reserved := map[string]bool{"fwgrpc": true, "grpc": true}
	for _, router := range []string{routerChi, routerGin} {
		data := projectData{ModulePath: "example.com/app", Router: router}
		rendered, err := render(filepath.Join("cmd", "main.go"), projectMainTmpl, data)
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(token.NewFileSet(), rendered.path, rendered.content, parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse the main.go template: %w", err)
		}
		for _, spec := range file.Imports {
			reserved[importName(spec)] = true
		}
		for name := range declaredNames(file) {
			reserved[name] = true
		}
	}
	return reserved, nil
}

// declaredNames returns every name a file declares, in any scope: its
// package-level declarations, and the parameters and variables of its
// functions.
func declaredNames(file *ast.File) map[string]bool {
	declared := map[string]bool{}
	addFields := func(fields *ast.FieldList) {
		if fields == nil {
			return
		}
		for _, field := range fields.List {
			for _, name := range field.Names {
				declared[name.Name] = true
			}
		}
	}
	addIdents := func(expressions ...ast.Expr) {
		for _, expression := range expressions {
			if ident, ok := expression.(*ast.Ident); ok {
				declared[ident.Name] = true
			}
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			declared[node.Name.Name] = true
			addFields(node.Recv)
		case *ast.FuncType:
			addFields(node.TypeParams)
			addFields(node.Params)
			addFields(node.Results)
		case *ast.AssignStmt:
			if node.Tok == token.DEFINE {
				addIdents(node.Lhs...)
			}
		case *ast.RangeStmt:
			if node.Tok == token.DEFINE {
				addIdents(node.Key, node.Value)
			}
		case *ast.ValueSpec:
			for _, ident := range node.Names {
				declared[ident.Name] = true
			}
		case *ast.TypeSpec:
			declared[node.Name.Name] = true
		}
		return true
	})
	delete(declared, "_")
	return declared
}

// checkHiddenImports reports a generated file that declares the name of one
// of its imports, such as a test variable named like the package it tests.
// The declaration would hide the import.
func checkHiddenImports(files []renderedFile) error {
	for _, rendered := range files {
		if filepath.Ext(rendered.path) != ".go" {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), rendered.path, rendered.content, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rendered.path, err)
		}
		declared := declaredNames(file)
		for _, spec := range file.Imports {
			if name := importName(spec); declared[name] {
				return fmt.Errorf("%s would declare %s, which hides its import of %s", filepath.Base(rendered.path), name, spec.Path.Value)
			}
		}
	}
	return nil
}

// checkGenerated parses the Go files of one or more packages and reports an
// identifier declared twice in a package, two imports under one name in a
// file, or an import whose name its package also declares. Callers include
// the files a later command could add, so a name that works now keeps
// working, and a module's own files when they add to it.
func checkGenerated(files []renderedFile) error {
	type parsedFile struct {
		path string
		file *ast.File
	}
	var parsed []parsedFile
	declared := map[string]map[string]string{}
	for _, rendered := range files {
		if filepath.Ext(rendered.path) != ".go" {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), rendered.path, rendered.content, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", rendered.path, err)
		}
		parsed = append(parsed, parsedFile{path: rendered.path, file: file})
		inPackage := declared[file.Name.Name]
		if inPackage == nil {
			inPackage = map[string]string{}
			declared[file.Name.Name] = inPackage
		}
		for _, name := range packageDeclarations(file) {
			if other, ok := inPackage[name]; ok {
				return fmt.Errorf(
					"package %s would declare %s twice, in %s and %s",
					file.Name.Name, name, filepath.Base(other), filepath.Base(rendered.path),
				)
			}
			inPackage[name] = rendered.path
		}
	}
	for _, p := range parsed {
		imported := map[string]string{}
		for _, spec := range p.file.Imports {
			name := importName(spec)
			if name == "_" || name == "." {
				continue
			}
			path := importedPath(spec)
			if other, ok := imported[name]; ok {
				return fmt.Errorf("%s would import %s and %s under one name, %s", filepath.Base(p.path), other, path, name)
			}
			imported[name] = path
			if _, ok := declared[p.file.Name.Name][name]; ok {
				return fmt.Errorf("%s would import %s as %s, which package %s also declares", filepath.Base(p.path), path, name, p.file.Name.Name)
			}
		}
	}
	return nil
}

// packageDeclarations returns the names a file declares in its package block.
func packageDeclarations(file *ast.File) []string {
	var declared []string
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Recv == nil && decl.Name.Name != "init" && decl.Name.Name != "_" {
				declared = append(declared, decl.Name.Name)
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					declared = append(declared, spec.Name.Name)
				case *ast.ValueSpec:
					for _, ident := range spec.Names {
						if ident.Name != "_" {
							declared = append(declared, ident.Name)
						}
					}
				}
			}
		}
	}
	return declared
}

// importName returns the name a file uses for an import. Without an explicit
// name it's the last path element, skipping a major version such as /v5.
// That matches the packages fw's templates import.
func importName(spec *ast.ImportSpec) string {
	if spec.Name != nil {
		return spec.Name.Name
	}
	elements := strings.Split(importedPath(spec), "/")
	name := elements[len(elements)-1]
	if len(elements) > 1 && isMajorVersion(name) {
		name = elements[len(elements)-2]
	}
	return name
}

func isMajorVersion(element string) bool {
	if len(element) < 2 || element[0] != 'v' {
		return false
	}
	_, err := strconv.Atoi(element[1:])
	return err == nil
}
