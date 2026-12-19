package generator

import (
	"fmt"
	"io"
	"path/filepath"
)

const (
	// ModuleTransportHTTP generates a native router-specific module handler.
	ModuleTransportHTTP = "http"
	// ModuleTransportGRPC generates protobuf definitions and a gRPC handler.
	ModuleTransportGRPC = "grpc"
	// ModuleTransportNone generates a module without a transport handler.
	ModuleTransportNone = "none"
)

// ModuleConfig configures generated module boundaries.
type ModuleConfig struct {
	Transport string
	Router    string
}

type moduleData struct {
	names
	ModulePath string // go module path, e.g. "github.com/you/myapp"
	Transport  string
	Router     string
}

// NewModule generates a flat, self-contained module package. It renders and
// checks every file before it writes any, and prints what it did to w.
func NewModule(w io.Writer, name, modPath string, config ModuleConfig) (err error) {
	n, err := parseName(name)
	if err != nil {
		return err
	}
	if err := validateModulePath(modPath); err != nil {
		return err
	}
	transport, err := moduleTransport(config.Transport)
	if err != nil {
		return err
	}
	var router string
	if transport == ModuleTransportHTTP {
		router, err = ResolveRouter(".", config.Router)
		if err != nil {
			return err
		}
	}
	if transport == ModuleTransportGRPC {
		if err := checkProtoTools(); err != nil {
			return err
		}
	}
	if err := checkNewName(name, n, modPath, kindModule); err != nil {
		return err
	}

	data := moduleData{
		names:      n,
		ModulePath: modPath,
		Transport:  transport,
		Router:     router,
	}
	if err := checkModuleFiles(name, data); err != nil {
		return err
	}
	files, err := renderModuleFiles(data, moduleTemplates(transport, router))
	if err != nil {
		return err
	}
	var proto renderedFile
	protoFile, pbOut := protoPaths(n)
	if transport == ModuleTransportGRPC {
		if proto, err = renderProto(n, protoFile, protoData{names: n, ModulePath: modPath}); err != nil {
			return err
		}
	}

	base := moduleDir(n)
	if err := validateLocalDirectoryPath(filepath.Dir(base)); err != nil {
		return err
	}
	if err := createGeneratedDir(base); err != nil {
		return err
	}
	defer cleanupGeneratedDir(base, &err)
	if err = writeRendered(w, files); err != nil {
		return err
	}
	if transport == ModuleTransportGRPC {
		if err = writeProto(w, proto, pbOut); err != nil {
			return err
		}
	}

	fmt.Fprintf(w, "\nModule %q created at %s\n", n.Kebab, base)
	fmt.Fprintf(w, "  package %s, type %s", n.Package, n.Pascal)
	if transport == ModuleTransportHTTP {
		fmt.Fprintf(w, ", route /%s", n.Kebab)
	}
	fmt.Fprintf(w, "\n\nDon't forget to register it in cmd/main.go:\n\n")
	fmt.Fprintf(w, "  import \"%s/internal/modules/%s\"\n\n", modPath, n.Package)
	fmt.Fprintf(w, "  app.RegisterModules(\n    %s.New(),\n  )\n\n", n.Package)
	if transport == ModuleTransportGRPC {
		fmt.Fprintf(w, "Ensure cmd/main.go configures a github.com/charlesonunze/fw/transport/grpc transport.\n")
		fmt.Fprintf(w, "Run 'go mod tidy' to add the generated gRPC dependencies.\n\n")
	}

	return nil
}

// moduleTemplate is one file of a module: its name after the package prefix,
// and its template.
type moduleTemplate struct {
	suffix string
	tmpl   string
}

// moduleTemplates lists the files of a module with the given transport.
func moduleTemplates(transport, router string) []moduleTemplate {
	templates := []moduleTemplate{
		{"_module.go", moduleWiringTmpl},
		{"_model.go", moduleModelTmpl},
		{"_service.go", moduleServiceTmpl},
		{"_repository.go", moduleRepositoryTmpl},
		{"_repository_memory.go", moduleMemoryRepositoryTmpl},
	}
	switch transport {
	case ModuleTransportHTTP:
		tmpl := moduleHTTPTmpl
		if router == routerGin {
			tmpl = moduleGinHTTPTmpl
		}
		templates = append(templates, moduleTemplate{"_http.go", tmpl})
	case ModuleTransportGRPC:
		templates = append(templates, moduleTemplate{"_grpc.go", moduleGRPCTmpl})
	}
	return templates
}

// renderModuleFiles renders a module's files in memory.
func renderModuleFiles(data moduleData, templates []moduleTemplate) ([]renderedFile, error) {
	prefix := filepath.Join(moduleDir(data.names), data.Package)
	files := make([]renderedFile, 0, len(templates))
	for _, t := range templates {
		file, err := render(prefix+t.suffix, t.tmpl, data)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// checkModuleFiles checks the files of a module that has every transport, for
// both routers, so a name that works for one transport can't break when the
// module gains another.
func checkModuleFiles(input string, data moduleData) error {
	for _, router := range []string{routerChi, routerGin} {
		all := data
		all.Transport, all.Router = ModuleTransportHTTP, router
		templates := append(moduleTemplates(ModuleTransportHTTP, router), moduleTemplate{"_grpc.go", moduleGRPCTmpl})
		files, err := renderModuleFiles(all, templates)
		if err != nil {
			return err
		}
		if err := checkGenerated(input, files); err != nil {
			return err
		}
	}
	return nil
}

func moduleTransport(transport string) (string, error) {
	if transport == "" {
		return ModuleTransportHTTP, nil
	}
	switch transport {
	case ModuleTransportHTTP, ModuleTransportGRPC, ModuleTransportNone:
		return transport, nil
	default:
		return "", fmt.Errorf("unsupported module transport %q: use http, grpc, or none", transport)
	}
}

var moduleModelTmpl = `package {{ .Package }}

// {{ .Pascal }} is the module's domain entity.
type {{ .Pascal }} struct {
	ID string ` + "`json:\"id\"`" + `
}
`

var moduleRepositoryTmpl = `package {{ .Package }}

import (
	"context"
	"errors"
)

// ErrNotFound indicates that the requested {{ .Kebab }} does not exist.
var ErrNotFound = errors.New("{{ .Kebab }} not found")

// Repository defines the persistence required by Service.
type Repository interface {
	Create(ctx context.Context, entity *{{ .Pascal }}) error
	FindByID(ctx context.Context, id string) (*{{ .Pascal }}, error)
}
`

var moduleServiceTmpl = `package {{ .Package }}

import (
	"context"

	"github.com/charlesonunze/fw"
)

// Service is the {{ .Kebab }} capability exposed to other modules.
type Service interface {
	fw.Service
	Create(ctx context.Context, entity *{{ .Pascal }}) error
	GetByID(ctx context.Context, id string) (*{{ .Pascal }}, error)
}

type service struct {
	repo Repository
}

// NewService creates a Service.
func NewService(repo Repository) *service {
	return &service{repo: repo}
}

// Name returns the service's operational identity.
func (*service) Name() string { return "{{ .Kebab }}.service" }

// Health reports whether the service is ready.
func (*service) Health(context.Context) error { return nil }

// Close cleans up resources held by the service.
func (*service) Close() error { return nil }

// Create creates a {{ .Kebab }}.
func (s *service) Create(ctx context.Context, entity *{{ .Pascal }}) error {
	return s.repo.Create(ctx, entity)
}

// GetByID returns a {{ .Kebab }} by ID.
func (s *service) GetByID(ctx context.Context, id string) (*{{ .Pascal }}, error) {
	return s.repo.FindByID(ctx, id)
}

var _ Service = (*service)(nil)
`

var moduleMemoryRepositoryTmpl = `package {{ .Package }}

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
)

// MemoryRepository stores {{ .Kebab }} records in memory.
type MemoryRepository struct {
	mu    sync.RWMutex
	items map[string]{{ .Pascal }}
}

// NewMemoryRepository creates an empty in-memory repository.
func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{
		items: make(map[string]{{ .Pascal }}),
	}
}

func (r *MemoryRepository) Create(_ context.Context, entity *{{ .Pascal }}) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	entity.ID = generateID()
	r.items[entity.ID] = *entity
	return nil
}

func (r *MemoryRepository) FindByID(_ context.Context, id string) (*{{ .Pascal }}, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entity, ok := r.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	return &entity, nil
}

func generateID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}
`

var moduleHTTPTmpl = `package {{ .Package }}

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
)

// HTTPHandler handles HTTP requests for the {{ .Kebab }} module.
type HTTPHandler struct {
	service Service
}

// NewHTTPHandler creates an HTTPHandler.
func NewHTTPHandler(service Service) *HTTPHandler {
	return &HTTPHandler{service: service}
}

// GetByID handles GET /{{ .Kebab }}/{id}.
func (h *HTTPHandler) GetByID(w http.ResponseWriter, r *http.Request) {
	entity, err := h.service.GetByID(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "{{ .Kebab }} not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return
	}

	writeJSON(w, http.StatusOK, entity)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
`

var moduleGinHTTPTmpl = `package {{ .Package }}

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

// HTTPHandler handles HTTP requests for the {{ .Kebab }} module.
type HTTPHandler struct {
	service Service
}

// NewHTTPHandler creates an HTTPHandler.
func NewHTTPHandler(service Service) *HTTPHandler {
	return &HTTPHandler{service: service}
}

// GetByID handles GET /{{ .Kebab }}/:id.
func (h *HTTPHandler) GetByID(c *gin.Context) {
	entity, err := h.service.GetByID(c.Request.Context(), c.Param("id"))
	if errors.Is(err, ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "{{ .Kebab }} not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
		return
	}
	c.JSON(http.StatusOK, entity)
}
`

var moduleGRPCTmpl = `package {{ .Package }}

import (
	"context"
	"errors"

	{{ .Package }}pb "{{ .ModulePath }}/internal/modules/{{ .Package }}/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// GRPCHandler exposes the {{ .Kebab }} service over gRPC.
type GRPCHandler struct {
	{{ .Package }}pb.Unimplemented{{ .Pascal }}ServiceServer
	service Service
}

// NewGRPCHandler creates a GRPCHandler.
func NewGRPCHandler(service Service) *GRPCHandler {
	return &GRPCHandler{service: service}
}

// Get{{ .Pascal }} handles the generated Get{{ .Pascal }} RPC.
func (h *GRPCHandler) Get{{ .Pascal }}(
	ctx context.Context,
	request *{{ .Package }}pb.Get{{ .Pascal }}Request,
) (*{{ .Package }}pb.Get{{ .Pascal }}Response, error) {
	entity, err := h.service.GetByID(ctx, request.GetId())
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, status.Error(codes.NotFound, "{{ .Kebab }} not found")
	case errors.Is(err, context.Canceled):
		return nil, status.Error(codes.Canceled, context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return nil, status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	case err != nil:
		return nil, status.Error(codes.Internal, "internal server error")
	}
	return &{{ .Package }}pb.Get{{ .Pascal }}Response{Id: entity.ID}, nil
}

// RegisterGRPC exposes the module's gRPC service.
func (m *Module) RegisterGRPC(server *grpc.Server) {
	{{ .Package }}pb.Register{{ .Pascal }}ServiceServer(server, m.handler)
}
`

var moduleWiringTmpl = `package {{ .Package }}

import (
	"context"

	"github.com/charlesonunze/fw"
	{{- if eq .Transport "http" }}
	fwrouter "github.com/charlesonunze/fw/adapters/{{ .Router }}"
	{{- if eq .Router "gin" }}
	"github.com/gin-gonic/gin"
	{{- else }}
	"github.com/go-chi/chi/v5"
	{{- end }}
	{{- end }}
)

// Module owns the {{ .Kebab }} domain and its transports.
type Module struct {
	service Service
	{{- if eq .Transport "http" }}
	handler *HTTPHandler
	{{- else if eq .Transport "grpc" }}
	handler *GRPCHandler
	{{- end }}
}

// Name identifies the {{ .Kebab }} module.
const Name fw.ModuleName = "{{ .Kebab }}"

// New creates a {{ .Kebab }} module.
func New() *Module {
	return &Module{}
}

// Name returns the module name.
func (m *Module) Name() fw.ModuleName { return Name }

// Imports declares this module's direct dependencies.
func (m *Module) Imports() []fw.ModuleName { return nil }

// Register constructs and exposes the module's services.
func (m *Module) Register(deps *fw.Deps) error {
	repo := NewMemoryRepository()
	m.service = NewService(repo)
	return deps.Services.Register(m.service, fw.As[Service]())
}

// Init completes the module's internal wiring.
func (m *Module) Init(_ context.Context, _ *fw.Deps) error {
	{{- if eq .Transport "http" }}
	m.handler = NewHTTPHandler(m.service)
	{{- else if eq .Transport "grpc" }}
	m.handler = NewGRPCHandler(m.service)
	{{- end }}
	return nil
}

	{{- if eq .Transport "http" }}
// RegisterRoutes exposes the module's HTTP routes.
{{- if eq .Router "gin" }}
func (m *Module) RegisterRoutes(r gin.IRouter) {
	r.Group("/{{ .Kebab }}").GET("/:id", m.handler.GetByID)
}
{{- else }}
func (m *Module) RegisterRoutes(r chi.Router) {
	r.Route("/{{ .Kebab }}", func(r chi.Router) {
		r.Get("/{id}", m.handler.GetByID)
	})
}
{{- end }}

var _ fwrouter.Module = (*Module)(nil)
	{{- end }}

// Health reports whether the module is ready.
func (m *Module) Health(ctx context.Context) error {
	if m.service == nil {
		return nil
	}
	return m.service.Health(ctx)
}

// Close releases resources owned by the module.
func (m *Module) Close() error {
	if m.service == nil {
		return nil
	}
	return m.service.Close()
}
`
