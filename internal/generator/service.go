package generator

import (
	"fmt"
	"path/filepath"
)

type serviceData struct {
	names
}

// NewService generates a standalone application service package.
func NewService(name, modPath string) (err error) {
	n, err := parseName(name)
	if err != nil {
		return err
	}
	if err := validateModulePath(modPath); err != nil {
		return err
	}

	data := serviceData{names: n}

	base := filepath.Join("internal", "services", n.Package)
	if err := validateLocalDirectoryPath(filepath.Dir(base)); err != nil {
		return err
	}
	if err := createGeneratedDir(base); err != nil {
		return err
	}
	defer cleanupGeneratedDir(base, &err)

	path := filepath.Join(base, n.Package+"_service.go")
	fmt.Printf("  create %s\n", path)
	if err = writeTemplate(path, serviceTmpl, data); err != nil {
		return err
	}

	fmt.Printf("\nService %q created at %s\n", n.Kebab, base)
	fmt.Printf("  package %s\n\n", n.Package)
	fmt.Printf("Register it in cmd/main.go:\n\n")
	fmt.Printf("  import \"%s/internal/services/%s\"\n\n", modPath, n.Package)
	fmt.Printf("  %sService := %s.New()\n", n.Camel, n.Package)
	fmt.Printf("  if err := app.RegisterService(%sService, fw.As[%s.Service]()); err != nil {\n", n.Camel, n.Package)
	fmt.Printf("    log.Fatal(err)\n  }\n\n")

	return nil
}

var serviceTmpl = `package {{ .Package }}

import (
	"context"

	"github.com/charlesonunze/fw"
)

// Service is the application-wide {{ .Kebab }} service contract.
type Service interface {
	fw.Service
}

type service struct{}

// New creates a {{ .Kebab }} service.
func New() Service {
	return &service{}
}

// Name returns the service's operational identity.
func (*service) Name() string { return "{{ .Kebab }}" }

// Health reports whether the service is ready.
func (*service) Health(context.Context) error { return nil }

// Close releases resources owned by the service.
func (*service) Close() error { return nil }

var _ Service = (*service)(nil)
`
