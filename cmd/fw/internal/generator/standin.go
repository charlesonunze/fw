package generator

import (
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// standIn replaces, in a decoupled service, a module that the decoupled
// module imports. It keeps the module's directory, package, Name and
// contract, and its service is a client that calls the module's own service
// remotely, so the decoupled module's code works unchanged.
type standIn struct {
	names          // the module's
	display string // its name in messages, such as order-item
	envVar  string // the variable that holds its service's address
	files   []renderedFile
}

// clientFile returns the path of the stand-in's client in the new project.
func (s standIn) clientFile() string {
	return filepath.Join(moduleDir(s.names), s.Package+"_client.go")
}

// standInData fills the stand-in's templates.
type standInData struct {
	Package   string // the module's package, such as orderitem
	Name      string // the value of its Name, such as order-item
	Display   string // its name in comments and messages
	EnvVar    string // such as ORDER_ITEM_URL or ORDER_ITEM_ADDR
	Transport string // http or grpc
	Imports   string // the client's import declaration
	Methods   []stubMethod
}

// stubMethod is a method of the client that the developer completes.
type stubMethod struct {
	Name      string
	Doc       string // the doc comment after the name
	Receiver  string // c, or empty when a parameter is named c
	Signature string // its parameters and results
	Body      string
}

// newStandIn reads the module in internal/modules/<dir> and renders its
// stand-in, whose client calls the module's service over transport, http or
// grpc. The files' paths are relative to the new project. It fails when the
// module has no Service interface, or one whose methods it can't read.
func newStandIn(dir, transport string) (standIn, error) {
	n, err := readModule(dir)
	if err != nil {
		return standIn{}, err
	}
	d, err := parseDependency(dir, n.Package)
	if err != nil {
		return standIn{}, err
	}
	contract, err := d.contract(n.Package)
	if err != nil {
		return standIn{}, err
	}
	methods, err := d.serviceMethods()
	if err != nil {
		return standIn{}, err
	}

	data := standInData{Package: n.Package, Name: d.moduleName(), Display: n.Package, Transport: transport}
	if parsed, err := parseName(data.Name); err == nil {
		data.Display = parsed.Kebab
	}
	if data.Name == "" {
		data.Name = data.Display
	}
	imports := importSet{"context": {path: "context"}}
	suffix, transportName := "URL", "HTTP"
	if transport == "grpc" {
		suffix, transportName = "ADDR", "gRPC"
		imports["grpc"] = importSpec{path: "google.golang.org/grpc"}
		imports["credentials"] = importSpec{path: "google.golang.org/grpc/credentials"}
	} else {
		imports["http"] = importSpec{path: "net/http"}
		imports["time"] = importSpec{path: "time"}
	}
	if len(methods) > 0 {
		imports["errors"] = importSpec{path: "errors"}
		imports["fmt"] = importSpec{path: "fmt"}
	}
	data.EnvVar = envVar(data.Display, suffix)
	for _, method := range methods {
		if err := imports.addQualifiers(method.file, method.typ); err != nil {
			return standIn{}, err
		}
		data.Methods = append(data.Methods, d.stub(method, n.Package, transportName))
	}
	data.Imports = imports.declaration()

	prefix := filepath.Join(moduleDir(n), n.Package)
	files := []renderedFile{{path: prefix + "_service.go", content: contract}}
	for _, file := range []struct{ suffix, tmpl string }{
		{"_client.go", standInClientTmpl},
		{"_module.go", standInModuleTmpl},
	} {
		rendered, err := render(prefix+file.suffix, file.tmpl, data)
		if err != nil {
			return standIn{}, err
		}
		files = append(files, rendered)
	}
	if err := checkGenerated(files); err != nil {
		return standIn{}, err
	}
	return standIn{names: n, display: data.Display, envVar: data.EnvVar, files: files}, nil
}

// standInsFor reads a stand-in for each of the modules in deps, which the
// module whose package is pkg imports. It skips, with the reason, each one
// it can't copy, and each whose package the modules file couldn't import
// beside the module's and fw.
func standInsFor(deps []string, pkg, transport string) ([]standIn, []string) {
	used := map[string]bool{"fw": true, pkg: true}
	var standIns []standIn
	var skipped []string
	for _, dep := range deps {
		s, err := newStandIn(dep, transport)
		if err == nil && used[s.Package] {
			err = fmt.Errorf("the modules file already imports a package named %s", s.Package)
		}
		if err != nil {
			skipped = append(skipped, fmt.Sprintf("no stand-in for %s: %v", dep, err))
			continue
		}
		used[s.Package] = true
		standIns = append(standIns, s)
	}
	return standIns, skipped
}

// missingUse is a use, in a decoupled module, of something its stand-in
// doesn't declare, such as user.NewMemoryRepository.
type missingUse struct {
	file string
	line int
	name string
}

// findMissingUses finds the uses, in the Go files under dir, of what the
// stand-ins don't declare. moduleName is the new project's module path.
func findMissingUses(dir, moduleName string, standIns []standIn) ([]missingUse, error) {
	type standInPackage struct {
		name     string
		declared map[string]bool
	}
	packages := map[string]standInPackage{}
	for _, s := range standIns {
		declared := map[string]bool{}
		for _, file := range s.files {
			parsed, err := parser.ParseFile(token.NewFileSet(), file.path, file.content, parser.SkipObjectResolution)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", file.path, err)
			}
			for _, name := range packageDeclarations(parsed) {
				declared[name] = true
			}
		}
		packages[moduleName+"/internal/modules/"+s.Dir] = standInPackage{name: s.Package, declared: declared}
	}

	var missing []missingUse
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".go" {
			return err
		}
		// Resolving objects tells a variable named like a package from it.
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		imported := map[string]map[string]bool{}
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return fmt.Errorf("parse import in %s: %w", path, err)
			}
			standIn, ok := packages[importPath]
			if !ok {
				continue
			}
			name := standIn.name
			if spec.Name != nil {
				name = spec.Name.Name
			}
			imported[name] = standIn.declared
		}
		ast.Inspect(file, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			qualifier, ok := selector.X.(*ast.Ident)
			if !ok || qualifier.Obj != nil {
				return true
			}
			if declared, ok := imported[qualifier.Name]; ok && !declared[selector.Sel.Name] {
				missing = append(missing, missingUse{
					file: path,
					line: fileSet.PositionFor(selector.Pos(), false).Line,
					name: qualifier.Name + "." + selector.Sel.Name,
				})
			}
			return true
		})
		return nil
	})
	return missing, err
}

// envVar returns the variable that holds the address of the service of the
// module named name, such as ORDER_ITEM_URL for order-item.
func envVar(name, suffix string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String() + "_" + suffix
}

// dependency is the code of a module that a decoupled module imports.
type dependency struct {
	fset  *token.FileSet
	files []*sourceFile
	types map[string]typeDecl // its type declarations, by name
}

// sourceFile is one of a dependency's Go files.
type sourceFile struct {
	path    string
	content []byte
	syntax  *ast.File
}

// typeDecl is a type declaration of a dependency.
type typeDecl struct {
	file *sourceFile
	decl *ast.GenDecl
	spec *ast.TypeSpec
}

// serviceMethod is a method of a dependency's Service.
type serviceMethod struct {
	name string
	typ  *ast.FuncType
	file *sourceFile
}

// parseDependency parses the Go files of package pkg in
// internal/modules/<dir>, apart from its tests.
func parseDependency(dir, pkg string) (*dependency, error) {
	path := filepath.Join("internal", "modules", dir)
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, fmt.Errorf("read module directory %s: %w", path, err)
	}
	d := &dependency{fset: token.NewFileSet(), types: map[string]typeDecl{}}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".go" || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		filePath := filepath.Join(path, entry.Name())
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("refuse to inspect non-regular Go file %s", filePath)
		}
		content, err := os.ReadFile(filePath)
		if err != nil {
			return nil, err
		}
		syntax, err := parser.ParseFile(d.fset, filePath, content, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", filePath, err)
		}
		if syntax.Name.Name != pkg {
			continue
		}
		file := &sourceFile{path: filePath, content: content, syntax: syntax}
		d.files = append(d.files, file)
		for _, decl := range syntax.Decls {
			general, ok := decl.(*ast.GenDecl)
			if !ok || general.Tok != token.TYPE {
				continue
			}
			for _, spec := range general.Specs {
				typeSpec := spec.(*ast.TypeSpec)
				if _, ok := d.types[typeSpec.Name.Name]; !ok {
					d.types[typeSpec.Name.Name] = typeDecl{file: file, decl: general, spec: typeSpec}
				}
			}
		}
	}
	return d, nil
}

// text returns the source of file between two positions.
func (d *dependency) text(file *sourceFile, from, to token.Pos) string {
	return string(file.content[d.fset.PositionFor(from, false).Offset:d.fset.PositionFor(to, false).Offset])
}

// moduleName returns the value of the dependency's const Name, or "" when it
// isn't a string literal.
func (d *dependency) moduleName() string {
	for _, file := range d.files {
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

// contract renders the stand-in's copy of the dependency's contract: its
// Service interface, the types that Service mentions and the types those
// mention, and its exported errors made with errors.New or fmt.Errorf. Each
// keeps its comments, and they keep their order in the dependency.
func (d *dependency) contract(pkg string) ([]byte, error) {
	service, ok := d.types["Service"]
	if !ok {
		return nil, errors.New("it has no Service interface")
	}
	if _, ok := service.spec.Type.(*ast.InterfaceType); !ok {
		return nil, errors.New("its Service is not an interface")
	}

	imports := importSet{}
	needed := map[*ast.TypeSpec]bool{}
	var walkErr error
	var visit func(name string)
	visit = func(name string) {
		decl, ok := d.types[name]
		if !ok || needed[decl.spec] {
			return
		}
		needed[decl.spec] = true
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
				if err := imports.add(decl.file, qualifier.Name); err != nil && walkErr == nil {
					walkErr = err
				}
			})
		}
		walkFieldTypes(decl.spec.TypeParams, walk)
		walk(decl.spec.Type)
	}
	visit("Service")
	if walkErr != nil {
		return nil, walkErr
	}

	var decls []string
	for _, file := range d.files {
		for _, decl := range file.syntax.Decls {
			general, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range general.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if needed[spec] {
						decls = append(decls, d.specText(file, general, spec))
					}
				case *ast.ValueSpec:
					if general.Tok != token.VAR || !isSentinelError(file, spec) {
						continue
					}
					for _, value := range spec.Values {
						ast.Inspect(value, func(node ast.Node) bool {
							if selector, ok := node.(*ast.SelectorExpr); ok {
								if qualifier, ok := selector.X.(*ast.Ident); ok {
									// Only imports: a selector on a variable needs none.
									_ = imports.add(file, qualifier.Name)
								}
							}
							return true
						})
					}
					decls = append(decls, d.specText(file, general, spec))
				}
			}
		}
	}

	source := "package " + pkg + "\n\n" + imports.declaration() + "\n" + strings.Join(decls, "\n\n") + "\n"
	formatted, err := format.Source([]byte(source))
	if err != nil {
		return nil, fmt.Errorf("format the copy of its contract: %w", err)
	}
	return formatted, nil
}

// specText returns the source of spec, which decl declares, as a declaration
// of its own, with its comments.
func (d *dependency) specText(file *sourceFile, decl *ast.GenDecl, spec ast.Spec) string {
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
		return d.text(file, start, end)
	}
	text := decl.Tok.String() + " " + d.text(file, spec.Pos(), end)
	if doc != nil {
		text = d.text(file, doc.Pos(), doc.End()) + "\n" + text
	}
	return text
}

// isSentinelError reports whether spec declares exported errors made with
// errors.New or fmt.Errorf, such as ErrNotFound.
func isSentinelError(file *sourceFile, spec *ast.ValueSpec) bool {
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

// serviceMethods returns the methods of the dependency's Service and of the
// interfaces it embeds, apart from fw.Service's, which the client always
// implements.
func (d *dependency) serviceMethods() ([]serviceMethod, error) {
	var methods []serviceMethod
	seen := map[string]bool{"Name": true, "Health": true, "Close": true}
	visited := map[string]bool{}
	var collect func(name string) error
	collect = func(name string) error {
		if visited[name] {
			return nil
		}
		visited[name] = true
		decl := d.types[name]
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
				if _, ok := d.types[embedded.Name]; ok {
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
			return fmt.Errorf("its Service embeds %s, whose methods fw can't read", d.text(decl.file, field.Type.Pos(), field.Type.End()))
		}
		return nil
	}
	if err := collect("Service"); err != nil {
		return nil, err
	}
	return methods, nil
}

// stub renders a client method with the signature of method. It returns zero
// values and an error that wraps errors.ErrUnsupported, or panics with that
// error when the method has no error result.
func (d *dependency) stub(method serviceMethod, pkg, transportName string) stubMethod {
	var results []ast.Expr
	if method.typ.Results != nil {
		for _, field := range method.typ.Results.List {
			for range max(len(field.Names), 1) {
				results = append(results, field.Type)
			}
		}
	}
	failure := fmt.Sprintf("fmt.Errorf(%q, errors.ErrUnsupported)", pkg+"."+method.name+" over "+transportName+": %w")
	stub := stubMethod{Name: method.name, Receiver: "c"}
	if len(results) > 0 && d.isError(results[len(results)-1]) {
		values := make([]string, 0, len(results))
		for _, result := range results[:len(results)-1] {
			value, _ := d.zero(method.file, result, 0)
			values = append(values, value)
		}
		stub.Body = "return " + strings.Join(append(values, failure), ", ")
		stub.Doc = "returns an error wrapping errors.ErrUnsupported until you write it."
	} else {
		stub.Body = "panic(" + failure + ")"
		stub.Doc = "panics until you write it, as it has no error result to return."
	}

	// Parameters named like what the body uses would hide it, so they lose
	// their names, and a parameter named c costs the receiver its name.
	used := identifiers(stub.Body)
	rename := func(name string) string {
		if name == "c" {
			stub.Receiver = ""
		}
		if used[name] {
			return "_"
		}
		return name
	}
	stub.Signature = "(" + d.fieldsText(method.file, method.typ.Params, rename) + ")"
	if results := d.fieldsText(method.file, method.typ.Results, rename); results != "" {
		if len(method.typ.Results.List) == 1 && len(method.typ.Results.List[0].Names) == 0 {
			stub.Signature += " " + results
		} else {
			stub.Signature += " (" + results + ")"
		}
	}
	return stub
}

// isError reports whether the type expr is the predeclared error.
func (d *dependency) isError(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	_, declared := d.types["error"]
	return ok && ident.Name == "error" && !declared
}

// fieldsText renders a parameter or result list without its parentheses,
// with names passed through rename.
func (d *dependency) fieldsText(file *sourceFile, fields *ast.FieldList, rename func(string) string) string {
	if fields == nil {
		return ""
	}
	var rendered []string
	for _, field := range fields.List {
		typeText := d.text(file, field.Type.Pos(), field.Type.End())
		if len(field.Names) == 0 {
			rendered = append(rendered, typeText)
			continue
		}
		var names []string
		for _, name := range field.Names {
			names = append(names, rename(name.Name))
		}
		rendered = append(rendered, strings.Join(names, ", ")+" "+typeText)
	}
	return strings.Join(rendered, ", ")
}

// zeroKind says what kind of expression a zero value is.
type zeroKind int

const (
	zeroConstant  zeroKind = iota // nil, 0, "" or false
	zeroComposite                 // such as User{}
	zeroUnknown                   // *new(T), for a type fw can't see into
)

// zero returns the zero value of the type expr, which file uses.
func (d *dependency) zero(file *sourceFile, expr ast.Expr, depth int) (string, zeroKind) {
	text := d.text(file, expr.Pos(), expr.End())
	unknown := "*new(" + text + ")"
	if depth > 8 {
		return unknown, zeroUnknown
	}
	switch expr := expr.(type) {
	case *ast.ParenExpr:
		return d.zero(file, expr.X, depth+1)
	case *ast.StarExpr, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.InterfaceType:
		return "nil", zeroConstant
	case *ast.ArrayType:
		if expr.Len == nil {
			return "nil", zeroConstant
		}
		return text + "{}", zeroComposite
	case *ast.StructType:
		return text + "{}", zeroComposite
	case *ast.Ident:
		if decl, ok := d.types[expr.Name]; ok {
			if decl.spec.TypeParams != nil {
				return unknown, zeroUnknown
			}
			return d.namedZero(decl, text, depth)
		}
		switch expr.Name {
		case "error", "any":
			return "nil", zeroConstant
		case "string":
			return `""`, zeroConstant
		case "bool":
			return "false", zeroConstant
		case "int", "int8", "int16", "int32", "int64",
			"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
			"byte", "rune", "float32", "float64", "complex64", "complex128":
			return "0", zeroConstant
		}
	case *ast.IndexExpr, *ast.IndexListExpr:
		// An instance of a generic type, such as Page[User].
		var base ast.Expr
		switch generic := expr.(type) {
		case *ast.IndexExpr:
			base = generic.X
		case *ast.IndexListExpr:
			base = generic.X
		}
		if ident, ok := base.(*ast.Ident); ok {
			if decl, ok := d.types[ident.Name]; ok {
				return d.namedZero(decl, text, depth)
			}
		}
	}
	return unknown, zeroUnknown
}

// namedZero returns the zero value of a type the dependency declares, which
// expression text names.
func (d *dependency) namedZero(decl typeDecl, text string, depth int) (string, zeroKind) {
	value, kind := d.zero(decl.file, decl.spec.Type, depth+1)
	switch kind {
	case zeroConstant:
		return value, kind
	case zeroComposite:
		return text + "{}", kind
	default:
		return "*new(" + text + ")", zeroUnknown
	}
}

// identifiers returns the identifiers in Go source.
func identifiers(source string) map[string]bool {
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", fset.Base(), len(source)), []byte(source), nil, 0)
	found := map[string]bool{}
	for {
		_, tok, literal := s.Scan()
		if tok == token.EOF {
			return found
		}
		if tok == token.IDENT {
			found[literal] = true
		}
	}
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
func (s importSet) add(file *sourceFile, name string) error {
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
func (s importSet) addQualifiers(file *sourceFile, expr ast.Expr) error {
	var err error
	walkType(expr, func(*ast.Ident) {}, func(qualifier *ast.Ident) {
		if addErr := s.add(file, qualifier.Name); addErr != nil && err == nil {
			err = addErr
		}
	})
	return err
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
func (f *sourceFile) importFor(name string) (importSpec, error) {
	var guesses []importSpec
	for _, spec := range f.syntax.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return importSpec{}, fmt.Errorf("parse import in %s: %w", f.path, err)
		}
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

var standInModuleTmpl = `package {{ .Package }}

import (
	"context"
	"errors"
	{{- if eq .Transport "grpc" }}
	"fmt"
	{{- end }}
	"os"

	"github.com/charlesonunze/fw"
)

// Name identifies the {{ .Display }} module. Modules that depend on it list it
// in Imports.
const Name fw.ModuleName = {{ printf "%q" .Name }}

// Module stands in for the {{ .Display }} module, which now runs as a service of
// its own. Service, and the types and errors it uses, are copied from that
// module, and the client that implements Service calls it over {{ if eq .Transport "grpc" }}gRPC{{ else }}HTTP{{ end }}.
type Module struct {
	service Service
}

// New creates a {{ .Display }} module.
func New() *Module {
	return &Module{}
}

// Name returns the module name.
func (m *Module) Name() fw.ModuleName { return Name }

// Imports declares this module's direct dependencies.
func (m *Module) Imports() []fw.ModuleName { return nil }

// Register creates the client for the {{ .Display }} service at {{ .EnvVar }}, and
// exposes it to the app.
func (m *Module) Register(deps *fw.Deps) error {
	{{- if eq .Transport "grpc" }}
	addr := os.Getenv("{{ .EnvVar }}")
	if addr == "" {
		return errors.New("{{ .EnvVar }} is not set: set it to the {{ .Display }} service's address, such as localhost:9090")
	}
	service, err := NewClient(addr)
	if err != nil {
		return fmt.Errorf("create the {{ .Display }} client: %w", err)
	}
	m.service = service
	{{- else }}
	baseURL := os.Getenv("{{ .EnvVar }}")
	if baseURL == "" {
		return errors.New("{{ .EnvVar }} is not set: set it to the {{ .Display }} service's URL, such as http://localhost:8080")
	}
	m.service = NewClient(baseURL)
	{{- end }}
	return deps.Services.Register(m.service, fw.As[Service]())
}

// Init has nothing to wire.
func (m *Module) Init(context.Context, *fw.Deps) error { return nil }

// Health reports whether the module is ready.
func (m *Module) Health(ctx context.Context) error {
	if m.service == nil {
		return nil
	}
	return m.service.Health(ctx)
}

// Close releases the client.
func (m *Module) Close() error {
	if m.service == nil {
		return nil
	}
	return m.service.Close()
}
`

var standInClientTmpl = `package {{ .Package }}

{{ .Imports }}
{{ if eq .Transport "grpc" -}}
// client calls the {{ .Display }} service over gRPC. Write each method's call
// to it.
type client struct {
	conn *grpc.ClientConn
}

// NewClient creates a Service that calls the {{ .Display }} service at addr, such
// as localhost:9090, over TLS with the system's root certificates. It
// connects on the first call.
func NewClient(addr string) (Service, error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(nil, "")))
	if err != nil {
		return nil, err
	}
	return &client{conn: conn}, nil
}
{{- else -}}
// client calls the {{ .Display }} service over HTTP. Write each method's
// request to it.
type client struct {
	baseURL string
	http    *http.Client
}

// NewClient creates a Service that calls the {{ .Display }} service at baseURL,
// such as http://localhost:8080. Each request times out after 10 seconds.
func NewClient(baseURL string) Service {
	return &client{baseURL: baseURL, http: &http.Client{Timeout: 10 * time.Second}}
}
{{- end }}

// Name returns the service's operational name, which is its module's name.
func (*client) Name() string { return string(Name) }

// Health reports the client ready. It doesn't call the {{ .Display }} service, so
// this service stays ready while that one is down.
func (*client) Health(context.Context) error { return nil }

{{ if eq .Transport "grpc" -}}
// Close closes the connection.
func (c *client) Close() error { return c.conn.Close() }
{{- else -}}
// Close closes the client's idle connections.
func (c *client) Close() error {
	c.http.CloseIdleConnections()
	return nil
}
{{- end }}
{{ range .Methods }}
// {{ .Name }} {{ .Doc }}
func ({{ .Receiver }} *client) {{ .Name }}{{ .Signature }} {
	{{ .Body }}
}
{{ end }}`
