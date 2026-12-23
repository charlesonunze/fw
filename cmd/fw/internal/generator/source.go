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
	"slices"
	"strconv"
	"strings"
)

// moduleSource is the code of a module in internal/modules.
type moduleSource struct {
	names
	files []*projectFile      // its package's files, apart from its tests
	types map[string]typeDecl // the types they declare, by name
}

// projectFile is a file of a project, in memory: one that fw read, or one
// that it's about to write.
type projectFile struct {
	path    string
	content []byte
	mode    fs.FileMode // its permissions, or 0 for the usual 0o644

	// Only a Go file has these.
	fset   *token.FileSet
	syntax *ast.File
}

// typeDecl is a type declaration, and the file it's in.
type typeDecl struct {
	file *projectFile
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
		path := moduleDir(dir)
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
		return nil, fmt.Errorf("module %q not found at %s: run 'fw gen module %s' first", input, moduleDir(n.Dir), input)
	case 1:
		return readModule(found[0])
	default:
		return nil, fmt.Errorf("module %q could be any of %s: give its directory's name", input, strings.Join(found, ", "))
	}
}

// readModule reads the module in internal/modules/<dir>. Its package is that
// of its first file.
func readModule(dir string) (*moduleSource, error) {
	path := moduleDir(dir)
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
func (m *moduleSource) functions() iter.Seq2[*projectFile, *ast.FuncDecl] {
	return func(yield func(*projectFile, *ast.FuncDecl) bool) {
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
func readGoDir(dir string, tests bool) ([]*projectFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read module directory %s: %w", dir, err)
	}
	var files []*projectFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != ".go" || strings.HasSuffix(name, "_test.go") != tests {
			continue
		}
		file, err := readFile(filepath.Join(dir, name), entry)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// readTree reads the Go files in dir and its subdirectories, and lists the
// paths of the other files there.
func readTree(dir string) (files []*projectFile, others []string, err error) {
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil || entry.IsDir():
			return err
		case filepath.Ext(path) == ".go":
			file, err := readFile(path, entry)
			files = append(files, file)
			return err
		default:
			others = append(others, path)
			return checkRegular(path, entry)
		}
	})
	return files, others, err
}

// readFile reads the file at path, and parses it if it's a Go file.
func readFile(path string, entry fs.DirEntry) (*projectFile, error) {
	if err := checkRegular(path, entry); err != nil {
		return nil, err
	}
	info, err := entry.Info()
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	file := &projectFile{path: path, content: content}
	if filepath.Ext(path) == ".go" {
		if file, err = parseGo(path, content); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	file.mode = info.Mode().Perm()
	return file, nil
}

// checkRegular refuses a symlink, which could lead out of the project, and
// anything else that isn't a regular file.
func checkRegular(path string, entry fs.DirEntry) error {
	if !entry.Type().IsRegular() {
		return fmt.Errorf("refuse to read non-regular file %s", path)
	}
	return nil
}

// parseGo returns the Go file with that path and content.
func parseGo(path string, content []byte) (*projectFile, error) {
	fset := token.NewFileSet()
	syntax, err := parser.ParseFile(fset, path, content, parser.ParseComments)
	if err != nil {
		return nil, err
	}
	return &projectFile{path: path, content: content, fset: fset, syntax: syntax}, nil
}

// offset returns the place of pos in the file's content.
func (f *projectFile) offset(pos token.Pos) int {
	return f.fset.PositionFor(pos, false).Offset
}

// text returns the source between two positions.
func (f *projectFile) text(from, to token.Pos) string {
	return string(f.content[f.offset(from):f.offset(to)])
}

// line returns the line of the file that pos is on, whatever its //line
// comments say.
func (f *projectFile) line(pos token.Pos) int {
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

// declares reports whether one of files declares name in its package.
func declares(files []*projectFile, name string) bool {
	return slices.ContainsFunc(files, func(file *projectFile) bool {
		return slices.Contains(packageDeclarations(file.syntax), name)
	})
}

// importedPath returns the path that spec imports. A file that parses has
// only valid ones.
func importedPath(spec *ast.ImportSpec) string {
	path, _ := strconv.Unquote(spec.Path.Value)
	return path
}
