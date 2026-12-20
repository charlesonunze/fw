package generator

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// maxNameLength bounds module and service names.
const maxNameLength = 64

// names holds every form of a module or service name. The fields are
// exported only because text/template can't read unexported ones.
type names struct {
	Package string // "orderitem": package, directory, file prefix, proto package
	Pascal  string // "OrderItem": exported identifiers
	Kebab   string // "order-item": const Name, routes, messages and comments
	Camel   string // "orderItem": variables in the printed wiring lines
}

// initialisms are the words that Pascal and Camel write in capitals. The list
// is staticcheck's default, so generated names pass its ST1003 check.
var initialisms = map[string]bool{
	"ACL": true, "AMQP": true, "API": true, "ASCII": true, "CPU": true, "CSS": true,
	"DB": true, "DNS": true, "EOF": true, "GID": true, "GUID": true, "HTML": true,
	"HTTP": true, "HTTPS": true, "ID": true, "IP": true, "JSON": true, "QPS": true,
	"RAM": true, "RPC": true, "RTP": true, "SIP": true, "SLA": true, "SMTP": true,
	"SQL": true, "SSH": true, "TCP": true, "TLS": true, "TS": true, "TTL": true,
	"UDP": true, "UI": true, "UID": true, "URI": true, "URL": true, "UTF8": true,
	"UUID": true, "VM": true, "XML": true, "XMPP": true, "XSRF": true, "XSS": true,
}

// parseName validates input and derives every form from its words. Words come
// only from the separators - and _, so order-item and order_item are the same
// name. fw never guesses where one word ends and the next begins: orderitem is
// one word.
func parseName(input string) (names, error) {
	if input == "" || len(input) > maxNameLength {
		return names{}, fmt.Errorf("invalid name %q: use 1-%d characters", input, maxNameLength)
	}
	invalid := fmt.Errorf("invalid name %q: use lowercase words separated by hyphens, such as order-item", input)
	if strings.IndexFunc(input, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_'
	}) >= 0 {
		return names{}, invalid
	}
	if input[0] < 'a' || input[0] > 'z' {
		return names{}, fmt.Errorf("invalid name %q: start with a lowercase letter", input)
	}
	words := strings.Split(strings.ReplaceAll(input, "_", "-"), "-")
	for _, word := range words {
		if word == "" {
			return names{}, invalid
		}
	}

	n := names{
		Package: strings.Join(words, ""),
		Pascal:  pascalWords(words),
		Kebab:   strings.Join(words, "-"),
		Camel:   words[0] + pascalWords(words[1:]),
	}
	if token.IsKeyword(n.Package) {
		return names{}, fmt.Errorf("invalid name %q: its package name %s is a Go keyword", input, n.Package)
	}
	return n, nil
}

func pascalWords(words []string) string {
	var result strings.Builder
	for _, word := range words {
		if upper := strings.ToUpper(word); initialisms[upper] {
			result.WriteString(upper)
			continue
		}
		result.WriteString(strings.ToUpper(word[:1]) + word[1:])
	}
	return result.String()
}

// isPackageName reports whether name is already in package form, as a module
// directory or proto file name must be.
func isPackageName(name string) bool {
	n, err := parseName(name)
	return err == nil && n.Package == name
}

// moduleDir returns the directory of the module named n.
func moduleDir(n names) string {
	return filepath.Join("internal", "modules", n.Package)
}

// moduleNames finds the existing module that input names and reads its words
// back from the module's const Name. A package name has lost the boundaries
// between words, so this is what keeps orderitem's type OrderItem, which code
// generated for the module later has to match.
func moduleNames(input string) (names, error) {
	n, err := parseName(input)
	if err != nil {
		return names{}, err
	}
	dir := moduleDir(n)
	if err := validateLocalDirectoryPath(dir); err != nil {
		return names{}, err
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		old := filepath.Join("internal", "modules", strings.ReplaceAll(n.Kebab, "-", "_"))
		if old != dir {
			if info, err := os.Lstat(old); err == nil && info.IsDir() {
				return names{}, fmt.Errorf(
					"module directory %s was made by an older fw: rename the directory, its package and its file prefixes to %s, then run this again",
					old, n.Package,
				)
			}
		}
		return names{}, fmt.Errorf("module %q not found at %s: run 'fw generate module %s' first", input, dir, input)
	}
	if err != nil {
		return names{}, fmt.Errorf("inspect module directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return names{}, fmt.Errorf("module path %s is not a directory", dir)
	}

	value, err := readConstName(dir)
	if errors.Is(err, errNoConstName) {
		return names{}, fmt.Errorf("module %s declares no const Name: add const Name fw.ModuleName = %q", dir, n.Kebab)
	}
	if err != nil {
		return names{}, err
	}
	declared, err := parseName(value)
	if err != nil {
		return names{}, fmt.Errorf("const Name in %s: %w", dir, err)
	}
	if declared.Package != n.Package {
		return names{}, fmt.Errorf("const Name %q in %s doesn't match its package %s", value, dir, n.Package)
	}
	return declared, nil
}

var errNoConstName = errors.New("no const Name")

// readConstName returns the string value of the package-level const Name
// declared in dir's Go files, skipping tests.
func readConstName(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read module directory %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if !entry.Type().IsRegular() {
			return "", fmt.Errorf("refuse to inspect non-regular Go file %s", path)
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return "", fmt.Errorf("parse %s: %w", path, err)
		}
		for _, decl := range file.Decls {
			general, ok := decl.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, spec := range general.Specs {
				value := spec.(*ast.ValueSpec)
				for i, ident := range value.Names {
					if ident.Name != "Name" || i >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[i].(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						return "", fmt.Errorf("const Name in %s must be a string literal", path)
					}
					return strconv.Unquote(literal.Value)
				}
			}
		}
	}
	return "", errNoConstName
}
