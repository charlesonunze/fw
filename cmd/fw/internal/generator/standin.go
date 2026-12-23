package generator

import (
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"slices"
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
	files   []*projectFile
}

// clientFile returns the path of the stand-in's client in the new project.
func (s standIn) clientFile() string {
	return modulePrefix(s.names) + "_client.go"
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
	m, err := readModule(dir)
	if err != nil {
		return standIn{}, err
	}
	contract, err := m.contract()
	if err != nil {
		return standIn{}, err
	}
	methods, err := m.serviceMethods()
	if err != nil {
		return standIn{}, err
	}

	data := standInData{Package: m.Package, Name: m.constName(), Display: m.Package, Transport: transport}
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
		data.Methods = append(data.Methods, m.stub(method, transportName))
	}
	data.Imports = imports.declaration()

	files, err := renderAll(modulePrefix(m.names), []fileTemplate{
		{"_client.go", standInClientTmpl},
		{"_module.go", standInModuleTmpl},
	}, data)
	if err != nil {
		return standIn{}, err
	}
	files = slices.Insert(files, 0, contract)
	if err := checkGenerated(files); err != nil {
		return standIn{}, err
	}
	return standIn{names: m.names, display: data.Display, envVar: data.EnvVar, files: files}, nil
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

// stub renders a client method with the signature of method. It returns zero
// values and an error that wraps errors.ErrUnsupported, or panics with that
// error when the method has no error result.
func (m *moduleSource) stub(method serviceMethod, transportName string) stubMethod {
	var results []ast.Expr
	if method.typ.Results != nil {
		for _, field := range method.typ.Results.List {
			for range max(len(field.Names), 1) {
				results = append(results, field.Type)
			}
		}
	}
	failure := fmt.Sprintf("fmt.Errorf(%q, errors.ErrUnsupported)", m.Package+"."+method.name+" over "+transportName+": %w")
	stub := stubMethod{Name: method.name, Receiver: "c"}
	if len(results) > 0 && m.isError(results[len(results)-1]) {
		values := make([]string, 0, len(results))
		for _, result := range results[:len(results)-1] {
			value, _ := m.zero(method.file, result, 0)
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
	stub.Signature = "(" + m.fieldsText(method.file, method.typ.Params, rename) + ")"
	if results := m.fieldsText(method.file, method.typ.Results, rename); results != "" {
		if len(method.typ.Results.List) == 1 && len(method.typ.Results.List[0].Names) == 0 {
			stub.Signature += " " + results
		} else {
			stub.Signature += " (" + results + ")"
		}
	}
	return stub
}

// isError reports whether the type expr is the predeclared error.
func (m *moduleSource) isError(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	_, declared := m.types["error"]
	return ok && ident.Name == "error" && !declared
}

// fieldsText renders a parameter or result list without its parentheses,
// with names passed through rename.
func (m *moduleSource) fieldsText(file *projectFile, fields *ast.FieldList, rename func(string) string) string {
	if fields == nil {
		return ""
	}
	var rendered []string
	for _, field := range fields.List {
		typeText := file.text(field.Type.Pos(), field.Type.End())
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
func (m *moduleSource) zero(file *projectFile, expr ast.Expr, depth int) (string, zeroKind) {
	text := file.text(expr.Pos(), expr.End())
	unknown := "*new(" + text + ")"
	if depth > 8 {
		return unknown, zeroUnknown
	}
	switch expr := expr.(type) {
	case *ast.ParenExpr:
		return m.zero(file, expr.X, depth+1)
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
		if decl, ok := m.types[expr.Name]; ok {
			if decl.spec.TypeParams != nil {
				return unknown, zeroUnknown
			}
			return m.namedZero(decl, text, depth)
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
		if decl, ok := m.types[typeName(expr)]; ok {
			return m.namedZero(decl, text, depth)
		}
	}
	return unknown, zeroUnknown
}

// namedZero returns the zero value of a type the module declares, which
// expression text names.
func (m *moduleSource) namedZero(decl typeDecl, text string, depth int) (string, zeroKind) {
	value, kind := m.zero(decl.file, decl.spec.Type, depth+1)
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
	return m.service.Health(ctx)
}

// Close releases the client. fw also calls it when Register fails, so there
// may be no client yet.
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
