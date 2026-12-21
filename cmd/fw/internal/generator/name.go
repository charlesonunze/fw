package generator

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// maxNameLength bounds module and service names.
const maxNameLength = 64

// names holds every form of a module or service name. The fields are
// exported only because text/template can't read unexported ones.
type names struct {
	Package string // "orderitem": package, file prefix, proto package
	Dir     string // "orderitem": directory, which a module's own code can name differently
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
	n.Dir = n.Package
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

// moduleDir returns the directory of the module named n.
func moduleDir(n names) string {
	return filepath.Join("internal", "modules", n.Dir)
}

// existingModule finds the module that input names and reads its names
// from its code. Input is the module's directory, or a name whose package
// form or underscore form is the directory, so order-item finds orderitem,
// and order_item from an older fw.
func existingModule(input string) (names, error) {
	n, err := parseName(input)
	if err != nil {
		return names{}, err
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
			return names{}, err
		}
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return names{}, fmt.Errorf("inspect module directory %s: %w", path, err)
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
		return names{}, fmt.Errorf("module %q not found at %s: run 'fw generate module %s' first", input, moduleDir(n), input)
	case 1:
		return readModule(found[0])
	default:
		return names{}, fmt.Errorf("module %q could be any of %s: give its directory's name", input, strings.Join(found, ", "))
	}
}

// readModule reads the names of the module in internal/modules/<dir> from
// its code. The package comes from its package clause, and the type from
// the Create method of its Service interface, which is what generated
// files use. A module without that method gets a type named after its
// package.
func readModule(dir string) (names, error) {
	path := filepath.Join("internal", "modules", dir)
	entries, err := os.ReadDir(path)
	if err != nil {
		return names{}, fmt.Errorf("read module directory %s: %w", path, err)
	}
	var pkg, entity string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".go" || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		filePath := filepath.Join(path, entry.Name())
		if !entry.Type().IsRegular() {
			return names{}, fmt.Errorf("refuse to inspect non-regular Go file %s", filePath)
		}
		file, err := parser.ParseFile(token.NewFileSet(), filePath, nil, parser.SkipObjectResolution)
		if err != nil {
			return names{}, fmt.Errorf("parse %s: %w", filePath, err)
		}
		if pkg == "" {
			pkg = file.Name.Name
		}
		if file.Name.Name == pkg && entity == "" {
			entity = createdType(file)
		}
	}
	if pkg == "" {
		return names{}, fmt.Errorf("module %s has no Go files", path)
	}

	var words []string
	switch {
	case entity != "":
		words = typeWords(entity)
	default:
		if n, err := parseName(pkg); err == nil {
			entity, words = n.Pascal, strings.Split(n.Kebab, "-")
		} else {
			entity, words = strings.ToUpper(pkg[:1])+pkg[1:], []string{strings.ToLower(pkg)}
		}
	}
	return names{
		Package: pkg,
		Dir:     dir,
		Pascal:  entity,
		Kebab:   strings.Join(words, "-"),
		Camel:   words[0] + pascalWords(words[1:]),
	}, nil
}

// createdType returns the type that a file's Service interface creates: the
// type of the parameter its Create method takes after the context.
func createdType(file *ast.File) string {
	for _, decl := range file.Decls {
		general, ok := decl.(*ast.GenDecl)
		if !ok || general.Tok != token.TYPE {
			continue
		}
		for _, spec := range general.Specs {
			typeSpec := spec.(*ast.TypeSpec)
			service, ok := typeSpec.Type.(*ast.InterfaceType)
			if !ok || typeSpec.Name.Name != "Service" {
				continue
			}
			for _, method := range service.Methods.List {
				function, ok := method.Type.(*ast.FuncType)
				if !ok || len(method.Names) != 1 || method.Names[0].Name != "Create" {
					continue
				}
				for _, parameter := range function.Params.List {
					reference, ok := referenceType(parameter.Type)
					if ok && reference.pointerDepth <= 1 && types.Universe.Lookup(reference.name) == nil {
						return reference.name
					}
				}
			}
		}
	}
	return ""
}

// typeWords splits a type name into lowercase words. A word starts at an
// upper-case letter that follows a lower-case letter or a digit, or that
// ends an initialism: OrderItem gives order and item, HTTPClient gives http
// and client, and S3Bucket gives s3 and bucket.
func typeWords(name string) []string {
	runes := []rune(name)
	var words []string
	start := 0
	for i := 1; i < len(runes); i++ {
		if !unicode.IsUpper(runes[i]) {
			continue
		}
		previous := runes[i-1]
		endsInitialism := unicode.IsUpper(previous) && i+1 < len(runes) && unicode.IsLower(runes[i+1])
		if unicode.IsLower(previous) || unicode.IsDigit(previous) || endsInitialism {
			words = append(words, strings.ToLower(string(runes[start:i])))
			start = i
		}
	}
	return append(words, strings.ToLower(string(runes[start:])))
}
