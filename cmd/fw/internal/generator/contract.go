package generator

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// constName returns the value of the module's const Name, or "" when it isn't
// a string literal.
func (m *moduleSource) constName() string {
	for _, file := range m.files {
		for _, decl := range file.syntax.Decls {
			general, ok := decl.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, spec := range general.Specs {
				value := spec.(*ast.ValueSpec)
				for i, name := range value.Names {
					if name.Name != "Name" || i >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[i].(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						return ""
					}
					unquoted, err := strconv.Unquote(literal.Value)
					if err != nil {
						return ""
					}
					return unquoted
				}
			}
		}
	}
	return ""
}

// contract renders the copy of the module's contract that its stand-in keeps:
// its Service interface, the types that Service mentions and the types those
// mention, and its exported errors made with errors.New or fmt.Errorf. Each
// keeps its comments, and they keep their order in the module.
func (m *moduleSource) contract() (*projectFile, error) {
	if _, ok := m.types["Service"]; !ok {
		return nil, errors.New("it has no Service interface")
	}
	if _, ok := m.interfaceNamed("Service"); !ok {
		return nil, errors.New("its Service is not an interface")
	}
	imports := importSet{}
	mentioned, err := m.mentionedTypes("Service", imports)
	if err != nil {
		return nil, err
	}

	var decls []string
	for _, file := range m.files {
		for _, decl := range file.syntax.Decls {
			general, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range general.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if mentioned[spec] {
						decls = append(decls, file.specText(general, spec))
					}
				case *ast.ValueSpec:
					if general.Tok == token.VAR && isSentinelError(file, spec) {
						imports.addSelectors(file, spec.Values)
						decls = append(decls, file.specText(general, spec))
					}
				}
			}
		}
	}

	source := "package " + m.Package + "\n\n" + imports.declaration() + "\n" + strings.Join(decls, "\n\n") + "\n"
	formatted, err := format.Source([]byte(source))
	if err != nil {
		return nil, fmt.Errorf("format the copy of its contract: %w", err)
	}
	return parseGo(modulePrefix(m.names)+"_service.go", formatted)
}

// mentionedTypes returns the declarations of the module's type name, the
// types that it mentions and the types those mention. It adds the packages
// they use to imports.
func (m *moduleSource) mentionedTypes(name string, imports importSet) (map[ast.Spec]bool, error) {
	mentioned := map[ast.Spec]bool{}
	var unclear error
	var visit func(name string)
	visit = func(name string) {
		decl, ok := m.types[name]
		if !ok || mentioned[decl.spec] {
			return
		}
		mentioned[decl.spec] = true
		parameters := map[string]bool{}
		if decl.spec.TypeParams != nil {
			for _, field := range decl.spec.TypeParams.List {
				for _, name := range field.Names {
					parameters[name.Name] = true
				}
			}
		}
		walk := func(expr ast.Expr) {
			walkType(expr, func(ident *ast.Ident) {
				if !parameters[ident.Name] {
					visit(ident.Name)
				}
			}, func(qualifier *ast.Ident) {
				unclear = cmp.Or(unclear, imports.add(decl.file, qualifier.Name))
			})
		}
		walkFieldTypes(decl.spec.TypeParams, walk)
		walk(decl.spec.Type)
	}
	visit(name)
	return mentioned, unclear
}

// specText returns the source of spec, which decl declares, as a declaration
// of its own, with its comments.
func (f *projectFile) specText(decl *ast.GenDecl, spec ast.Spec) string {
	var doc, comment *ast.CommentGroup
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		doc, comment = spec.Doc, spec.Comment
	case *ast.ValueSpec:
		doc, comment = spec.Doc, spec.Comment
	}
	end := spec.End()
	if comment != nil {
		end = comment.End()
	}
	if !decl.Lparen.IsValid() {
		start := decl.Pos()
		if decl.Doc != nil {
			start = decl.Doc.Pos()
		}
		return f.text(start, end)
	}
	text := decl.Tok.String() + " " + f.text(spec.Pos(), end)
	if doc != nil {
		text = f.text(doc.Pos(), doc.End()) + "\n" + text
	}
	return text
}

// isSentinelError reports whether spec declares exported errors made with
// errors.New or fmt.Errorf, such as ErrNotFound.
func isSentinelError(file *projectFile, spec *ast.ValueSpec) bool {
	if len(spec.Values) != len(spec.Names) {
		return false
	}
	for i, name := range spec.Names {
		if !name.IsExported() || !strings.HasPrefix(name.Name, "Err") {
			return false
		}
		call, ok := spec.Values[i].(*ast.CallExpr)
		if !ok {
			return false
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		qualifier, ok := selector.X.(*ast.Ident)
		if !ok {
			return false
		}
		imported, err := file.importFor(qualifier.Name)
		if err != nil {
			return false
		}
		newError := imported.path == "errors" && selector.Sel.Name == "New"
		wrappedError := imported.path == "fmt" && selector.Sel.Name == "Errorf"
		if !newError && !wrappedError {
			return false
		}
	}
	return true
}

// serviceMethod is a method of a module's Service.
type serviceMethod struct {
	name string
	typ  *ast.FuncType
	file *projectFile
}

// serviceMethods returns the methods of the module's Service and of the
// interfaces it embeds, apart from fw.Service's, which the client always
// implements.
func (m *moduleSource) serviceMethods() ([]serviceMethod, error) {
	var methods []serviceMethod
	seen := map[string]bool{"Name": true, "Health": true, "Close": true}
	visited := map[string]bool{}
	var collect func(name string) error
	collect = func(name string) error {
		if visited[name] {
			return nil
		}
		visited[name] = true
		decl := m.types[name]
		iface, ok := decl.spec.Type.(*ast.InterfaceType)
		if !ok || decl.spec.TypeParams != nil {
			return fmt.Errorf("its Service embeds %s, which isn't an interface fw can read", name)
		}
		for _, field := range iface.Methods.List {
			if function, ok := field.Type.(*ast.FuncType); ok && len(field.Names) > 0 {
				for _, method := range field.Names {
					if !seen[method.Name] {
						seen[method.Name] = true
						methods = append(methods, serviceMethod{name: method.Name, typ: function, file: decl.file})
					}
				}
				continue
			}
			switch embedded := field.Type.(type) {
			case *ast.Ident:
				if _, ok := m.types[embedded.Name]; ok {
					if err := collect(embedded.Name); err != nil {
						return err
					}
					continue
				}
			case *ast.SelectorExpr:
				if qualifier, ok := embedded.X.(*ast.Ident); ok && embedded.Sel.Name == "Service" {
					if imported, err := decl.file.importFor(qualifier.Name); err == nil && imported.path == fwImportPath {
						continue
					}
				}
			}
			return fmt.Errorf("its Service embeds %s, whose methods fw can't read", decl.file.text(field.Type.Pos(), field.Type.End()))
		}
		return nil
	}
	if err := collect("Service"); err != nil {
		return nil, err
	}
	return methods, nil
}

// walkType calls name for each identifier in the type expression expr that
// could name a type, and qualifier for each package name it uses.
func walkType(expr ast.Expr, name, qualifier func(*ast.Ident)) {
	walk := func(expr ast.Expr) { walkType(expr, name, qualifier) }
	switch expr := expr.(type) {
	case *ast.Ident:
		name(expr)
	case *ast.SelectorExpr:
		if x, ok := expr.X.(*ast.Ident); ok {
			qualifier(x)
		}
	case *ast.StarExpr:
		walk(expr.X)
	case *ast.ParenExpr:
		walk(expr.X)
	case *ast.Ellipsis:
		walk(expr.Elt)
	case *ast.ArrayType:
		if expr.Len != nil {
			walk(expr.Len)
		}
		walk(expr.Elt)
	case *ast.MapType:
		walk(expr.Key)
		walk(expr.Value)
	case *ast.ChanType:
		walk(expr.Value)
	case *ast.FuncType:
		walkFieldTypes(expr.TypeParams, walk)
		walkFieldTypes(expr.Params, walk)
		walkFieldTypes(expr.Results, walk)
	case *ast.StructType:
		walkFieldTypes(expr.Fields, walk)
	case *ast.InterfaceType:
		walkFieldTypes(expr.Methods, walk)
	case *ast.IndexExpr:
		walk(expr.X)
		walk(expr.Index)
	case *ast.IndexListExpr:
		walk(expr.X)
		for _, index := range expr.Indices {
			walk(index)
		}
	case *ast.UnaryExpr: // ~T in a constraint
		walk(expr.X)
	case *ast.BinaryExpr: // A | B in a constraint, or an array length
		walk(expr.X)
		walk(expr.Y)
	}
}

// walkFieldTypes calls walk for the type of each field in fields.
func walkFieldTypes(fields *ast.FieldList, walk func(ast.Expr)) {
	if fields == nil {
		return
	}
	for _, field := range fields.List {
		walk(field.Type)
	}
}

// importSet holds the imports of a generated file, by the name the file
// uses for each.
type importSet map[string]importSpec

// importSpec is an import, and whether a file names it explicitly.
type importSpec struct {
	path    string
	aliased bool
}

// add adds the import that file refers to as name.
func (s importSet) add(file *projectFile, name string) error {
	imported, err := file.importFor(name)
	if err != nil {
		return err
	}
	if other, ok := s[name]; ok {
		if other.path != imported.path {
			return fmt.Errorf("it imports %s and %s under one name, %s", other.path, imported.path, name)
		}
		imported.aliased = imported.aliased || other.aliased
	}
	s[name] = imported
	return nil
}

// addQualifiers adds the imports that the type expr, from file, uses.
func (s importSet) addQualifiers(file *projectFile, expr ast.Expr) error {
	var unclear error
	walkType(expr, func(*ast.Ident) {}, func(qualifier *ast.Ident) {
		unclear = cmp.Or(unclear, s.add(file, qualifier.Name))
	})
	return unclear
}

// addSelectors adds the imports that values, from file, use.
func (s importSet) addSelectors(file *projectFile, values []ast.Expr) {
	for _, value := range values {
		ast.Inspect(value, func(node ast.Node) bool {
			if selector, ok := node.(*ast.SelectorExpr); ok {
				if qualifier, ok := selector.X.(*ast.Ident); ok {
					// A selector on a variable needs no import.
					_ = s.add(file, qualifier.Name)
				}
			}
			return true
		})
	}
}

// declaration renders the set as an import declaration, with the standard
// library first.
func (s importSet) declaration() string {
	var standard, other []string
	for name, imported := range s {
		line := strconv.Quote(imported.path)
		if imported.aliased {
			line = name + " " + line
		}
		if first, _, _ := strings.Cut(imported.path, "/"); strings.Contains(first, ".") {
			other = append(other, line)
		} else {
			standard = append(standard, line)
		}
	}
	if len(standard)+len(other) == 0 {
		return ""
	}
	slices.Sort(standard)
	slices.Sort(other)
	var b strings.Builder
	b.WriteString("import (\n")
	for _, line := range standard {
		b.WriteString("\t" + line + "\n")
	}
	if len(standard) > 0 && len(other) > 0 {
		b.WriteString("\n")
	}
	for _, line := range other {
		b.WriteString("\t" + line + "\n")
	}
	b.WriteString(")\n")
	return b.String()
}

// importFor returns the import that the file refers to as name.
func (f *projectFile) importFor(name string) (importSpec, error) {
	var guesses []importSpec
	for _, spec := range f.syntax.Imports {
		importPath := importedPath(spec)
		switch {
		case spec.Name != nil:
			if spec.Name.Name == name {
				return importSpec{path: importPath, aliased: true}, nil
			}
		case importName(spec) == name:
			return importSpec{path: importPath}, nil
		case strings.Contains(path.Base(importPath), name):
			// A package named unlike the end of its path, such as yaml for
			// gopkg.in/yaml.v3. The copy names it explicitly.
			guesses = append(guesses, importSpec{path: importPath, aliased: true})
		}
	}
	if len(guesses) == 1 {
		return guesses[0], nil
	}
	return importSpec{}, fmt.Errorf("%s uses %s, but fw can't tell which import that is", filepath.Base(f.path), name)
}
