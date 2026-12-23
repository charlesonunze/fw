package generator

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// moduleSource is the code of a module in internal/modules.
type moduleSource struct {
	names
	files []*sourceFile       // its package's files, apart from its tests
	types map[string]typeDecl // the types they declare, by name
}

// sourceFile is a Go file, parsed.
type sourceFile struct {
	path    string
	content []byte
	fset    *token.FileSet
	syntax  *ast.File
}

// typeDecl is a type declaration, and the file it's in.
type typeDecl struct {
	file *sourceFile
	spec *ast.TypeSpec
}

// existingModule finds the module that input names and reads it. Input is
// the module's directory, or a name whose package form or underscore form is
// the directory, so order-item finds orderitem, and order_item from an older
// fw.
func existingModule(input string) (*moduleSource, error) {
	n, err := parseName(input)
	if err != nil {
		return nil, err
	}
	var found []string
	seen := map[string]bool{}
	for _, dir := range []string{input, n.Package, strings.ReplaceAll(n.Kebab, "-", "_"), n.Kebab} {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		path := filepath.Join("internal", "modules", dir)
		if err := validateLocalDirectoryPath(path); err != nil {
			return nil, err
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect module directory %s: %w", path, err)
		}
		if !info.IsDir() {
			continue
		}
		if dir == input {
			return readModule(dir)
		}
		found = append(found, dir)
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("module %q not found at %s: run 'fw gen module %s' first", input, moduleDir(n), input)
	case 1:
		return readModule(found[0])
	default:
		return nil, fmt.Errorf("module %q could be any of %s: give its directory's name", input, strings.Join(found, ", "))
	}
}

// readModule reads the module in internal/modules/<dir>. Its package is that
// of its first file.
func readModule(dir string) (*moduleSource, error) {
	path := filepath.Join("internal", "modules", dir)
	files, err := readGoDir(path, false)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("module %s has no Go files", path)
	}
	pkg := files[0].syntax.Name.Name
	m := &moduleSource{types: map[string]typeDecl{}}
	for _, file := range files {
		if file.syntax.Name.Name != pkg {
			continue
		}
		m.files = append(m.files, file)
		for _, decl := range file.syntax.Decls {
			general, ok := decl.(*ast.GenDecl)
			if !ok || general.Tok != token.TYPE {
				continue
			}
			for _, spec := range general.Specs {
				typeSpec := spec.(*ast.TypeSpec)
				if _, ok := m.types[typeSpec.Name.Name]; !ok {
					m.types[typeSpec.Name.Name] = typeDecl{file: file, spec: typeSpec}
				}
			}
		}
	}
	m.names = moduleNames(dir, pkg, m.createdType())
	return m, nil
}

// interfaceNamed returns the interface that the module's package declares as
// name, if there is one.
func (m *moduleSource) interfaceNamed(name string) (*ast.InterfaceType, bool) {
	decl, ok := m.types[name]
	if !ok {
		return nil, false
	}
	declared, ok := decl.spec.Type.(*ast.InterfaceType)
	return declared, ok
}

// functions yields the functions and methods that the module's package
// declares, each with its file.
func (m *moduleSource) functions() iter.Seq2[*sourceFile, *ast.FuncDecl] {
	return func(yield func(*sourceFile, *ast.FuncDecl) bool) {
		for _, file := range m.files {
			for _, decl := range file.syntax.Decls {
				if function, ok := decl.(*ast.FuncDecl); ok && !yield(file, function) {
					return
				}
			}
		}
	}
}

// readGoDir reads the Go files directly in dir, either its tests or the rest.
func readGoDir(dir string, tests bool) ([]*sourceFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read module directory %s: %w", dir, err)
	}
	var files []*sourceFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") != tests {
			continue
		}
		file, err := readGoFile(filepath.Join(dir, name), entry)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// readGoTree reads the Go files in dir and its subdirectories.
func readGoTree(dir string) ([]*sourceFile, error) {
	var files []*sourceFile
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		file, err := readGoFile(path, entry)
		if err != nil {
			return err
		}
		files = append(files, file)
		return nil
	})
	return files, err
}

// readGoFile reads and parses the Go file at path. It refuses one that isn't
// a regular file, such as a symlink.
func readGoFile(path string, entry fs.DirEntry) (*sourceFile, error) {
	if !entry.Type().IsRegular() {
		return nil, fmt.Errorf("refuse to inspect non-regular Go file %s", path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	syntax, err := parser.ParseFile(fset, path, content, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &sourceFile{path: path, content: content, fset: fset, syntax: syntax}, nil
}

// text returns the source between two positions.
func (f *sourceFile) text(from, to token.Pos) string {
	return string(f.content[f.fset.PositionFor(from, false).Offset:f.fset.PositionFor(to, false).Offset])
}

// line returns the line of the file that pos is on, whatever its //line
// comments say.
func (f *sourceFile) line(pos token.Pos) int {
	return f.fset.PositionFor(pos, false).Line
}

// typeName returns the name of the type that expr refers to, such as User for
// *User and Page for Page[User]. It's empty for a type without a name of its
// own, and for one of another package.
func typeName(expr ast.Expr) string {
	switch expr := expr.(type) {
	case *ast.Ident:
		return expr.Name
	case *ast.StarExpr:
		return typeName(expr.X)
	case *ast.ParenExpr:
		return typeName(expr.X)
	case *ast.IndexExpr:
		return typeName(expr.X)
	case *ast.IndexListExpr:
		return typeName(expr.X)
	default:
		return ""
	}
}

// importedPath returns the path that spec imports. A file that parses has
// only valid ones.
func importedPath(spec *ast.ImportSpec) string {
	path, _ := strconv.Unquote(spec.Path.Value)
	return path
}
