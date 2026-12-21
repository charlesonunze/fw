package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// modulesFile lists a project's modules for cmd/main.go to register. fw new
// writes it, and fw generate module adds each new module to it. Projects
// made before it existed register modules in cmd/main.go instead.
var modulesFile = filepath.Join("internal", "modules", "modules.go")

const fwImportPath = "github.com/charlesonunze/fw"

// modulesFileContent is the modules file that fw new writes. fw generate
// module adds to the list that All returns, and leaves the rest of the file
// as it is.
const modulesFileContent = `// Package modules lists the application's modules.
package modules

import (
	"github.com/charlesonunze/fw"
)

// All returns the modules that cmd/main.go registers. fw generate module adds
// each new module to the list.
func All() []fw.Module {
	return []fw.Module{}
}
`

// errAlreadyImported reports a modules file that already imports a module,
// so there's nothing to add.
var errAlreadyImported = errors.New("it already imports the module")

// existingModulesFile is the project's modules file, as fw found it.
type existingModulesFile struct {
	regular bool // fw reads and updates only a regular file
	content []byte
	mode    os.FileMode
}

// readModulesFile returns the project's modules file, or nil when the project
// has none.
func readModulesFile() (*existingModulesFile, error) {
	info, err := os.Lstat(modulesFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", modulesFile, err)
	}
	if !info.Mode().IsRegular() {
		return &existingModulesFile{}, nil
	}
	content, err := os.ReadFile(modulesFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", modulesFile, err)
	}
	return &existingModulesFile{regular: true, content: content, mode: info.Mode().Perm()}, nil
}

// modulesFileNames returns every name that the modules file fw new writes
// imports or declares, and every name the project's own modules file uses,
// apart from its import of the module itself. A module with one of these
// names couldn't be imported there. A modules file that fw can't read or
// parse adds no names, because fw won't update it.
func modulesFileNames(existing *existingModulesFile, importPath string) (map[string]bool, error) {
	template, err := parser.ParseFile(token.NewFileSet(), modulesFile, modulesFileContent, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse the modules.go template: %w", err)
	}
	files := []*ast.File{template}
	if existing != nil && existing.regular {
		if file, err := parser.ParseFile(token.NewFileSet(), modulesFile, existing.content, parser.SkipObjectResolution); err == nil {
			files = append(files, file)
		}
	}
	reserved := map[string]bool{}
	for _, file := range files {
		for _, spec := range file.Imports {
			if path, err := strconv.Unquote(spec.Path.Value); err == nil && path == importPath {
				continue
			}
			reserved[importName(spec)] = true
		}
		for name := range declaredNames(file) {
			reserved[name] = true
		}
	}
	return reserved, nil
}

// addToModulesFile imports a module in the modules file and adds the
// module's New() to the end of the list that All returns. The rest of the
// file stays as it was. It returns errAlreadyImported if the file imports
// the module already, and otherwise says why it can't find the list.
func addToModulesFile(content []byte, importPath, pkg string) ([]byte, error) {
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, modulesFile, content, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("it doesn't parse: %w", err)
	}
	offset := fileSet.File(file.Pos()).Offset

	var fwImport *ast.ImportSpec
	for _, spec := range file.Imports {
		switch path, _ := strconv.Unquote(spec.Path.Value); path {
		case importPath:
			return nil, errAlreadyImported
		case fwImportPath:
			fwImport = spec
		}
	}
	if fwImport == nil {
		return nil, fmt.Errorf("it doesn't import %s", fwImportPath)
	}
	list, err := moduleList(file, importName(fwImport))
	if err != nil {
		return nil, err
	}

	type edit struct {
		start, end int
		text       string
	}
	var edits []edit

	// The import goes after the last one in fw's import declaration, in a
	// group of its own when fw's import is the last.
	quoted := strconv.Quote(importPath)
	for _, decl := range file.Decls {
		general, ok := decl.(*ast.GenDecl)
		if !ok || general.Tok != token.IMPORT || !containsSpec(general, fwImport) {
			continue
		}
		if general.Lparen.IsValid() {
			text := quoted + "\n"
			if general.Specs[len(general.Specs)-1] == fwImport {
				text = "\n" + text
			}
			at := offset(general.Rparen)
			edits = append(edits, edit{at, at, text})
		} else {
			spec := string(content[offset(fwImport.Pos()):offset(fwImport.End())])
			edits = append(edits, edit{
				offset(general.Pos()), offset(general.End()),
				"import (\n" + spec + "\n\n" + quoted + "\n)",
			})
		}
	}

	// The module goes on a line of its own after the last element, and after
	// a line comment that follows that element's comma. A list on one line
	// becomes one element per line.
	element := pkg + ".New()"
	if len(list.Elts) == 0 {
		at := offset(list.Rbrace)
		edits = append(edits, edit{at, at, "\n" + element + ",\n"})
	} else {
		line := func(pos token.Pos) int { return fileSet.Position(pos).Line }
		lastElement := list.Elts[len(list.Elts)-1]
		if line(list.Lbrace) == line(list.Elts[0].Pos()) {
			at := offset(list.Lbrace) + 1
			edits = append(edits, edit{at, at, "\n"})
		}
		last := offset(lastElement.End())
		if at, ok := afterComma(content[last:offset(list.Rbrace)]); ok {
			text := "\n" + element + ","
			if line(list.Rbrace) == line(lastElement.End()) {
				text += "\n"
			}
			edits = append(edits, edit{last + at, last + at, text})
		} else {
			edits = append(edits, edit{last, last, ",\n" + element + ",\n"})
		}
	}

	// Apply the edits from the end, so each one's offsets stay valid.
	sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	updated := string(content)
	for _, e := range edits {
		updated = updated[:e.start] + e.text + updated[e.end:]
	}
	formatted, err := format.Source([]byte(updated))
	if err != nil {
		return nil, fmt.Errorf("adding the module made it invalid Go: %w", err)
	}
	return formatted, nil
}

// moduleList finds the one []fw.Module literal in the function All.
func moduleList(file *ast.File, fwName string) (*ast.CompositeLit, error) {
	var lists []*ast.CompositeLit
	for _, decl := range file.Decls {
		function, ok := decl.(*ast.FuncDecl)
		if !ok || function.Recv != nil || function.Name.Name != "All" || function.Body == nil {
			continue
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			if list, ok := node.(*ast.CompositeLit); ok && isModuleSlice(list.Type, fwName) {
				lists = append(lists, list)
			}
			return true
		})
	}
	if len(lists) != 1 {
		return nil, fmt.Errorf("its function All doesn't build exactly one []fw.Module list")
	}
	return lists[0], nil
}

// isModuleSlice reports whether expression is the type []fw.Module, with fw
// imported under fwName.
func isModuleSlice(expression ast.Expr, fwName string) bool {
	slice, ok := expression.(*ast.ArrayType)
	if !ok || slice.Len != nil {
		return false
	}
	if fwName == "." {
		ident, ok := slice.Elt.(*ast.Ident)
		return ok && ident.Name == "Module"
	}
	selector, ok := slice.Elt.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != "Module" {
		return false
	}
	ident, ok := selector.X.(*ast.Ident)
	return ok && ident.Name == fwName
}

func containsSpec(decl *ast.GenDecl, target ast.Spec) bool {
	for _, spec := range decl.Specs {
		if spec == target {
			return true
		}
	}
	return false
}

// afterComma takes the source between a list's last element and its closing
// brace. If the element is followed by a comma, it returns the offset just
// past the comma, or the end of the line when a line comment follows the
// comma there.
func afterComma(between []byte) (int, bool) {
	fileSet := token.NewFileSet()
	file := fileSet.AddFile("", fileSet.Base(), len(between))
	var s scanner.Scanner
	s.Init(file, between, nil, scanner.ScanComments)
	commaEnd, commaLine := -1, 0
	for {
		pos, tok, literal := s.Scan()
		switch {
		case tok == token.EOF:
			return commaEnd, commaEnd >= 0
		case tok == token.COMMA:
			commaEnd, commaLine = file.Offset(pos)+1, file.Line(pos)
		case tok == token.COMMENT && commaEnd >= 0:
			start := file.Offset(pos)
			if file.Line(pos) != commaLine || !strings.HasPrefix(literal, "//") {
				return commaEnd, true
			}
			if end := bytes.IndexByte(between[start:], '\n'); end >= 0 {
				return start + end, true
			}
			return len(between), true
		}
	}
}
