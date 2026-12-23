package generator

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// modulesFile lists a project's modules for cmd/main.go to register. fw new
// writes it, and fw gen module adds each new module to it. Projects made
// before it existed register modules in cmd/main.go instead.
var modulesFile = filepath.Join("internal", "modules", "modules.go")

const fwImportPath = "github.com/charlesonunze/fw"

// modulesFileContent is the modules file that fw new writes. fw gen module
// adds to the list that All returns, and leaves the rest of the file as it
// is.
const modulesFileContent = `// Package modules lists the application's modules.
package modules

import (
	"github.com/charlesonunze/fw"
)

// All returns the modules that cmd/main.go registers. fw gen module adds each
// new module to the list.
func All() []fw.Module {
	return []fw.Module{}
}
`

// Why fw doesn't add a module to the modules file, when that needs a message
// of its own, or none.
var (
	errNoModulesFile   = errors.New("the project has no modules file")
	errAlreadyImported = errors.New("it already imports the module")
)

// readModulesFile returns the project's modules file, or nil when the project
// has none. One that isn't a regular file, such as a symlink, has no content:
// fw neither reads nor updates it.
func readModulesFile() (*projectFile, error) {
	info, err := os.Lstat(modulesFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect %s: %w", modulesFile, err)
	}
	file := &projectFile{path: modulesFile, mode: info.Mode()}
	if file.mode.IsRegular() {
		if file.content, err = os.ReadFile(modulesFile); err != nil {
			return nil, fmt.Errorf("read %s: %w", modulesFile, err)
		}
	}
	return file, nil
}

// modulesFileNames returns every name that the modules file fw new writes
// imports or declares, and every name the project's own modules file uses,
// apart from its import of the module itself. A module with one of these
// names couldn't be imported there. A modules file that doesn't parse adds
// no names, because fw won't update it.
func modulesFileNames(existing *projectFile, importPath string) (map[string]bool, error) {
	template, err := parseGo(modulesFile, []byte(modulesFileContent))
	if err != nil {
		return nil, fmt.Errorf("parse the modules.go template: %w", err)
	}
	files := []*projectFile{template}
	if file, err := parseGo(modulesFile, existing.content); err == nil {
		files = append(files, file)
	}
	reserved := map[string]bool{}
	for _, file := range files {
		for _, spec := range file.syntax.Imports {
			if importedPath(spec) != importPath {
				reserved[importName(spec)] = true
			}
		}
		for name := range declaredNames(file.syntax) {
			reserved[name] = true
		}
	}
	return reserved, nil
}

// listModule returns the project's modules file with a module added, for the
// caller to write. The error says why fw can't add it.
func listModule(importPath, pkg string) (*projectFile, error) {
	file, err := readModulesFile()
	switch {
	case err != nil:
		return nil, err
	case file == nil:
		return nil, errNoModulesFile
	case !file.mode.IsRegular():
		return nil, errors.New("it isn't a regular file")
	}
	file.content, err = addToModulesFile(file.content, importPath, pkg)
	return file, err
}

// printRegistration says how to register a module by hand, when unlisted says
// why fw didn't add it to the modules file.
func printRegistration(w io.Writer, importPath, pkg string, unlisted error) {
	switch {
	case unlisted == nil || errors.Is(unlisted, errAlreadyImported):
	case errors.Is(unlisted, errNoModulesFile):
		fmt.Fprintf(w, "Don't forget to register it in cmd/main.go:\n\n")
		fmt.Fprintf(w, "  import %q\n\n", importPath)
		fmt.Fprintf(w, "  app.RegisterModules(\n    %s.New(),\n  )\n\n", pkg)
	default:
		fmt.Fprintf(w, "fw couldn't add it to %s, because %v. Add it by hand:\n\n", modulesFile, unlisted)
		fmt.Fprintf(w, "  import %q\n\n", importPath)
		fmt.Fprintf(w, "  %s.New(),\n\n", pkg)
	}
}

// addToModulesFile imports a module in the modules file and adds the
// module's New() to the end of the list that All returns. The rest of the
// file stays as it was. It returns errAlreadyImported if the file imports
// the module already, and otherwise says why it can't find the list.
func addToModulesFile(content []byte, importPath, pkg string) ([]byte, error) {
	file, err := parseGo(modulesFile, content)
	if err != nil {
		return nil, fmt.Errorf("it doesn't parse: %w", err)
	}
	var fwImport *ast.ImportSpec
	for _, spec := range file.syntax.Imports {
		switch importedPath(spec) {
		case importPath:
			return nil, errAlreadyImported
		case fwImportPath:
			fwImport = spec
		}
	}
	if fwImport == nil {
		return nil, fmt.Errorf("it doesn't import %s", fwImportPath)
	}
	list, err := moduleList(file.syntax, importName(fwImport))
	if err != nil {
		return nil, err
	}

	// Go puts imports first, so the edits are in the file's order. Applying
	// them from the end keeps each one's offsets valid.
	edits := append([]edit{importEdit(file, fwImport, importPath)}, elementEdits(file, list, pkg+".New()")...)
	updated := string(content)
	for _, e := range slices.Backward(edits) {
		updated = updated[:e.start] + e.text + updated[e.end:]
	}
	formatted, err := format.Source([]byte(updated))
	if err != nil {
		return nil, fmt.Errorf("adding the module made it invalid Go: %w", err)
	}
	return formatted, nil
}

// edit replaces the source between two offsets.
type edit struct {
	start, end int
	text       string
}

// importEdit adds an import after the last one in fw's import declaration,
// in a group of its own when fw's import is the last.
func importEdit(file *projectFile, fwImport *ast.ImportSpec, importPath string) edit {
	var decl *ast.GenDecl
	for _, each := range file.syntax.Decls {
		if general, ok := each.(*ast.GenDecl); ok && slices.Contains(general.Specs, ast.Spec(fwImport)) {
			decl = general
		}
	}
	quoted := strconv.Quote(importPath)
	if !decl.Lparen.IsValid() {
		spec := file.text(fwImport.Pos(), fwImport.End())
		return edit{file.offset(decl.Pos()), file.offset(decl.End()), "import (\n" + spec + "\n\n" + quoted + "\n)"}
	}
	text := quoted + "\n"
	if decl.Specs[len(decl.Specs)-1] == fwImport {
		text = "\n" + text
	}
	end := file.offset(decl.Rparen)
	return edit{end, end, text}
}

// elementEdits adds an element to list, on a line of its own after the last
// one, and after a line comment that follows that one's comma. A list on one
// line becomes one element per line.
func elementEdits(file *projectFile, list *ast.CompositeLit, element string) []edit {
	end := file.offset(list.Rbrace)
	if len(list.Elts) == 0 {
		return []edit{{end, end, "\n" + element + ",\n"}}
	}
	var edits []edit
	if file.line(list.Lbrace) == file.line(list.Elts[0].Pos()) {
		at := file.offset(list.Lbrace) + 1
		edits = append(edits, edit{at, at, "\n"})
	}
	lastElement := list.Elts[len(list.Elts)-1]
	last := file.offset(lastElement.End())
	at, ok := afterComma(file.content[last:end])
	if !ok {
		return append(edits, edit{last, last, ",\n" + element + ",\n"})
	}
	text := "\n" + element + ","
	if file.line(list.Rbrace) == file.line(lastElement.End()) {
		text += "\n"
	}
	return append(edits, edit{last + at, last + at, text})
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
		return nil, errors.New("its function All doesn't build exactly one []fw.Module list")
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
