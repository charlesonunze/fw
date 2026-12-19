package generator

import (
	"fmt"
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

// NewModule generates a flat, self-contained module package.
func NewModule(name, modPath string, config ModuleConfig) (err error) {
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

	data := moduleData{
		names:      n,
		ModulePath: modPath,
		Transport:  transport,
		Router:     router,
	}

	base := moduleDir(n)
	if err := validateLocalDirectoryPath(filepath.Dir(base)); err != nil {
		return err
	}
	if err := createGeneratedDir(base); err != nil {
		return err
	}
	defer cleanupGeneratedDir(base, &err)

	type moduleFile struct {
		path string
		tmpl string
	}
	prefix := filepath.Join(base, n.Package)
	files := []moduleFile{
		{prefix + "_module.go", moduleWiringTmpl},
		{prefix + "_model.go", moduleModelTmpl},
		{prefix + "_service.go", moduleServiceTmpl},
		{prefix + "_repository.go", moduleRepositoryTmpl},
		{prefix + "_repository_memory.go", moduleMemoryRepositoryTmpl},
	}
	switch transport {
	case ModuleTransportHTTP:
		tmpl := moduleHTTPTmpl
		if router == routerGin {
			tmpl = moduleGinHTTPTmpl
		}
		files = append(files, moduleFile{prefix + "_http.go", tmpl})
	case ModuleTransportGRPC:
		files = append(files, moduleFile{prefix + "_grpc.go", moduleGRPCTmpl})
	}

	for _, file := range files {
		fmt.Printf("  create %s\n", file.path)
		if err = writeTemplate(file.path, file.tmpl, data); err != nil {
			return err
		}
	}
	if transport == ModuleTransportGRPC {
		if err = NewProto(name, modPath); err != nil {
			return err
		}
	}

	fmt.Printf("\nModule %q created at %s\n", n.Kebab, base)
	fmt.Printf("  package %s, type %s", n.Package, n.Pascal)
	if transport == ModuleTransportHTTP {
		fmt.Printf(", route /%s", n.Kebab)
	}
	fmt.Printf("\n\nDon't forget to register it in cmd/main.go:\n\n")
	fmt.Printf("  import \"%s/internal/modules/%s\"\n\n", modPath, n.Package)
	fmt.Printf("  app.RegisterModules(\n    %s.New(),\n  )\n\n", n.Package)
	if transport == ModuleTransportGRPC {
		fmt.Printf("Ensure cmd/main.go configures a github.com/charlesonunze/fw/transport/grpc transport.\n")
		fmt.Printf("Run 'go mod tidy' to add the generated gRPC dependencies.\n\n")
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
