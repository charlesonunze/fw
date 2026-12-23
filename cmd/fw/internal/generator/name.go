package generator

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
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

// moduleDir returns the path of a module's directory, dir, in its project.
func moduleDir(dir string) string {
	return filepath.Join("internal", "modules", dir)
}

// modulePrefix returns what the paths of a module's files start with, such
// as internal/modules/user/user.
func modulePrefix(n names) string {
	return filepath.Join(moduleDir(n.Dir), n.Package)
}

// moduleImportPath returns the import path of the module in the directory
// dir of the project at modPath.
func moduleImportPath(modPath, dir string) string {
	return modPath + "/internal/modules/" + dir
}

// underPath reports whether path is root, or something below it.
func underPath(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

// moduleNames returns the names of the module in internal/modules/<dir>,
// whose package is pkg. The rest come from entity, the type its Service
// creates, which is what generated files use. A module without one gets a
// type named after its package.
func moduleNames(dir, pkg, entity string) names {
	var words []string
	if entity != "" {
		words = typeWords(entity)
	} else if n, err := parseName(pkg); err == nil {
		entity, words = n.Pascal, strings.Split(n.Kebab, "-")
	} else {
		entity, words = strings.ToUpper(pkg[:1])+pkg[1:], []string{strings.ToLower(pkg)}
	}
	return names{
		Package: pkg,
		Dir:     dir,
		Pascal:  entity,
		Kebab:   strings.Join(words, "-"),
		Camel:   words[0] + pascalWords(words[1:]),
	}
}

// createdType returns the type that the module's Service creates, which its
// Create method takes after the context, or "" when there's none.
func (m *moduleSource) createdType() string {
	service, ok := m.interfaceNamed("Service")
	if !ok {
		return ""
	}
	for _, method := range service.Methods.List {
		create, ok := method.Type.(*ast.FuncType)
		if !ok || len(method.Names) != 1 || method.Names[0].Name != "Create" {
			continue
		}
		for _, parameter := range create.Params.List {
			if name := typeName(parameter.Type); name != "" && types.Universe.Lookup(name) == nil {
				return name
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
