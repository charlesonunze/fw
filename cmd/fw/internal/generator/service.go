package generator

import (
	"cmp"
	"fmt"
	"io"
	"path/filepath"
)

// NewService generates a standalone application service package and its
// test. It renders and checks both files before it writes either, and prints
// what it did to w.
func NewService(w io.Writer, name, modPath string) (err error) {
	n, err := parseName(name)
	if err != nil {
		return err
	}
	if err := checkNewName(name, n, modPath, kindService); err != nil {
		return err
	}

	base := filepath.Join("internal", "services", n.Package)
	files, err := renderAll(filepath.Join(base, n.Package), []fileTemplate{
		{"_service.go", serviceTmpl},
		{"_service_test.go", serviceTestTmpl},
	}, templateData{names: n, ModulePath: modPath})
	if err != nil {
		return err
	}
	if err := cmp.Or(checkGenerated(files), checkHiddenImports(files)); err != nil {
		return fmt.Errorf("invalid name %q: %w", name, err)
	}

	if err := validateLocalDirectoryPath(filepath.Dir(base)); err != nil {
		return err
	}
	if err := createGeneratedDir(base); err != nil {
		return err
	}
	defer cleanupGeneratedDir(base, &err)
	if err = createFiles(w, "", files...); err != nil {
		return err
	}

	fmt.Fprintf(w, "\nService %q created at %s\n", n.Kebab, base)
	fmt.Fprintf(w, "  package %s\n\n", n.Package)
	fmt.Fprintf(w, "Register it in cmd/main.go:\n\n")
	fmt.Fprintf(w, "  import \"%s/internal/services/%s\"\n\n", modPath, n.Package)
	fmt.Fprintf(w, "  %sService := %s.New()\n", n.Camel, n.Package)
	fmt.Fprintf(w, "  if err := app.RegisterService(%sService, fw.As[%s.Service]()); err != nil {\n", n.Camel, n.Package)
	fmt.Fprintf(w, "    log.Fatal(err)\n  }\n\n")

	return nil
}

var serviceTmpl = `package {{ .Package }}

import (
	"context"

	"github.com/charlesonunze/fw"
)

// Name is the service's operational name.
const Name = "{{ .Kebab }}"

// Service is the application-wide {{ .Kebab }} service contract.
type Service interface {
	fw.Service
}

type service struct{}

// New creates a {{ .Kebab }} service.
func New() Service {
	return &service{}
}

// Name returns the service's operational name.
func (*service) Name() string { return Name }

// Health reports whether the service is ready.
func (*service) Health(context.Context) error { return nil }

// Close releases resources owned by the service.
func (*service) Close() error { return nil }
`

var serviceTestTmpl = `package {{ .Package }}_test

import (
	"testing"

	"{{ .ModulePath }}/internal/services/{{ .Package }}"
)

func TestService(t *testing.T) {
	service := {{ .Package }}.New()

	if got := service.Name(); got != {{ .Package }}.Name {
		t.Errorf("Name() = %q, want %q", got, {{ .Package }}.Name)
	}
	if err := service.Health(t.Context()); err != nil {
		t.Errorf("Health() error = %v", err)
	}
	if err := service.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}
`
