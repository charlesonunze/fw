package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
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

// writeRendered creates each file, refusing to overwrite one that exists.
func writeRendered(w io.Writer, files []renderedFile) error {
	for _, file := range files {
		fmt.Fprintf(w, "  create %s\n", file.path)
		if err := writeFileExclusive(file.path, file.content, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// checkNewName rejects a name for a new module or service when Go couldn't
// import its package, when cmd/main.go couldn't import it beside its own
// names, or when the other kind already has a package with that name.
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

	reserved, err := mainNames()
	if err != nil {
		return err
	}
	if reserved[n.Package] {
		return fmt.Errorf("invalid name %q: cmd/main.go already uses the name %s, so it couldn't import the %s", input, n.Package, kind)
	}

	other := kindService
	if kind == kindService {
		other = kindModule
	}
	otherDir := filepath.Join("internal", other+"s", n.Package)
	if _, err := os.Lstat(otherDir); err == nil {
		return fmt.Errorf("invalid name %q: %s %s already exists, and cmd/main.go can't import two packages named %s", input, other, otherDir, n.Package)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect %s: %w", otherDir, err)
	}
	return nil
}

// mainNames returns every name that a generated cmd/main.go imports or
// declares, for both routers, plus fwgrpc and grpc, which gRPC users add.
func mainNames() (map[string]bool, error) {
	reserved := map[string]bool{"fwgrpc": true, "grpc": true}
	for _, router := range []string{routerChi, routerGin} {
		data := projectData{ProjectName: "app", ModulePath: "example.com/app", Router: router}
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
		ast.Inspect(file, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.FuncDecl:
				reserved[node.Name.Name] = true
			case *ast.AssignStmt:
				if node.Tok == token.DEFINE {
					for _, expression := range node.Lhs {
						if ident, ok := expression.(*ast.Ident); ok {
							reserved[ident.Name] = true
						}
					}
				}
			case *ast.ValueSpec:
				for _, ident := range node.Names {
					reserved[ident.Name] = true
				}
			}
			return true
		})
	}
	delete(reserved, "_")
	return reserved, nil
}

// checkGenerated parses the generated Go files of one or more packages and
// rejects a name whose code would declare an identifier twice in a package,
// or import two packages under one name in a file. Callers include the files
// a later command could add, so a name that works now keeps working.
func checkGenerated(input string, files []renderedFile) error {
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
			return fmt.Errorf("parse generated %s: %w", rendered.path, err)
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
					"invalid name %q: package %s would declare %s twice, in %s and %s",
					input, file.Name.Name, name, filepath.Base(other), filepath.Base(rendered.path),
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
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("parse import in generated %s: %w", p.path, err)
			}
			if other, ok := imported[name]; ok {
				return fmt.Errorf("invalid name %q: %s would import %s and %s under one name, %s", input, filepath.Base(p.path), other, path, name)
			}
			imported[name] = path
			if _, ok := declared[p.file.Name.Name][name]; ok {
				return fmt.Errorf("invalid name %q: %s would import %s as %s, which package %s also declares", input, filepath.Base(p.path), path, name, p.file.Name.Name)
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
	path, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return ""
	}
	elements := strings.Split(path, "/")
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
