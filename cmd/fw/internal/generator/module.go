package generator

import (
	"errors"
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
	protoFile, _ := protoPaths(n)
	if transport == ModuleTransportGRPC {
		if proto, err = renderProto(n, protoFile, protoData{names: n, ModulePath: modPath}); err != nil {
			return err
		}
	}

	// Add the module to the modules file in memory, so a file that fw can't
	// update is known before anything is written.
	importPath := modPath + "/internal/modules/" + n.Dir
	existing, err := readModulesFile()
	if err != nil {
		return err
	}
	var listed []byte  // the modules file with the module added
	var unlisted error // why fw can't add the module to it
	switch {
	case existing == nil:
	case !existing.regular:
		unlisted = errors.New("it isn't a regular file")
	default:
		listed, unlisted = addToModulesFile(existing.content, importPath, n.Package)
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
		if err = writeProto(w, proto, modPath); err != nil {
			return err
		}
		defer removeProtoOnError(proto.path, &err)
	}
	if listed != nil {
		fmt.Fprintf(w, "  update %s\n", modulesFile)
		if err = writeFileAtomic(modulesFile, listed, existing.mode); err != nil {
			return err
		}
	}
	if transport == ModuleTransportGRPC {
		requireGRPCTransport(w)
	}

	fmt.Fprintf(w, "\nModule %q created at %s\n", n.Kebab, base)
	fmt.Fprintf(w, "  package %s, type %s", n.Package, n.Pascal)
	if transport == ModuleTransportHTTP {
		fmt.Fprintf(w, ", route /%s", n.Kebab)
	}
	fmt.Fprintf(w, "\n\n")
	switch {
	case existing == nil:
		fmt.Fprintf(w, "Don't forget to register it in cmd/main.go:\n\n")
		fmt.Fprintf(w, "  import %q\n\n", importPath)
		fmt.Fprintf(w, "  app.RegisterModules(\n    %s.New(),\n  )\n\n", n.Package)
	case unlisted != nil && !errors.Is(unlisted, errAlreadyImported):
		fmt.Fprintf(w, "fw couldn't add it to %s, because %v. Add it by hand:\n\n", modulesFile, unlisted)
		fmt.Fprintf(w, "  import %q\n\n", importPath)
		fmt.Fprintf(w, "  %s.New(),\n\n", n.Package)
	}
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

// moduleTemplates lists the files of a module with the given transport. The
// module file is the same for every transport.
func moduleTemplates(transport, router string) []moduleTemplate {
	templates := []moduleTemplate{
		{"_module.go", moduleWiringTmpl},
		{"_model.go", moduleModelTmpl},
		{"_service.go", moduleServiceTmpl},
		{"_repository.go", moduleRepositoryTmpl},
		{"_repository_memory.go", moduleMemoryRepositoryTmpl},
		{"_service_test.go", moduleServiceTestTmpl},
	}
	if transport != ModuleTransportNone {
		templates = append(templates, transportTemplate(transport, router))
	}
	return templates
}

// transportTemplate returns the file that serves a module over a transport.
func transportTemplate(transport, router string) moduleTemplate {
	switch {
	case transport == ModuleTransportGRPC:
		return moduleTemplate{"_grpc.go", moduleGRPCTmpl}
	case router == routerGin:
		return moduleTemplate{"_http.go", moduleGinHTTPTmpl}
	default:
		return moduleTemplate{"_http.go", moduleHTTPTmpl}
	}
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
		templates := append(moduleTemplates(ModuleTransportHTTP, router), transportTemplate(ModuleTransportGRPC, ""))
		files, err := renderModuleFiles(all, templates)
		if err != nil {
			return err
		}
		if err := checkGenerated(files); err != nil {
			return fmt.Errorf("invalid name %q: %w", input, err)
		}
		if err := checkHiddenImports(files); err != nil {
			return fmt.Errorf("invalid name %q: %w", input, err)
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

// NewService creates a Service that stores {{ .Kebab }} records in repo.
func NewService(repo Repository) Service {
	return &service{repo: repo}
}

// Name returns the service's operational name, which is its module's name.
func (*service) Name() string { return string(Name) }

// Health reports whether the service is ready.
func (*service) Health(context.Context) error { return nil }

// Close cleans up resources held by the service.
func (*service) Close() error { return nil }

// Create stores a new {{ .Kebab }} and sets its ID.
func (s *service) Create(ctx context.Context, entity *{{ .Pascal }}) error {
	return s.repo.Create(ctx, entity)
}

// GetByID returns the {{ .Kebab }} with the given ID, or ErrNotFound.
func (s *service) GetByID(ctx context.Context, id string) (*{{ .Pascal }}, error) {
	return s.repo.FindByID(ctx, id)
}
`

var moduleServiceTestTmpl = `package {{ .Package }}_test

import (
	"errors"
	"testing"

	"{{ .ModulePath }}/internal/modules/{{ .Dir }}"
)

func TestServiceCreatesAndGets{{ .Pascal }}(t *testing.T) {
	service := {{ .Package }}.NewService({{ .Package }}.NewMemoryRepository())

	created := &{{ .Package }}.{{ .Pascal }}{}
	if err := service.Create(t.Context(), created); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if created.ID == "" {
		t.Fatal("Create() set no ID")
	}
	got, err := service.GetByID(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("GetByID(%q) error = %v", created.ID, err)
	}
	if got.ID != created.ID {
		t.Errorf("GetByID(%q) returned ID %q", created.ID, got.ID)
	}
}

func TestServiceReportsUnknown{{ .Pascal }}(t *testing.T) {
	service := {{ .Package }}.NewService({{ .Package }}.NewMemoryRepository())

	if _, err := service.GetByID(t.Context(), "unknown"); !errors.Is(err, {{ .Package }}.ErrNotFound) {
		t.Fatalf("GetByID(unknown) error = %v, want %v", err, {{ .Package }}.ErrNotFound)
	}
}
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
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/charlesonunze/fw"
	fwrouter "github.com/charlesonunze/fw/adapters/chi"
	"github.com/go-chi/chi/v5"
)

// RegisterRoutes exposes the module's HTTP routes.
func (m *Module) RegisterRoutes(r chi.Router) {
	h := NewHTTPHandler(m.service, m.logger)
	r.Route("/{{ .Kebab }}", func(r chi.Router) {
		r.Post("/", h.Create)
		r.Get("/{id}", h.GetByID)
	})
}

var _ fwrouter.Module = (*Module)(nil)

// HTTPHandler serves {{ .Kebab }} requests over HTTP.
type HTTPHandler struct {
	service Service
	logger  fw.Logger
}

// NewHTTPHandler creates an HTTPHandler that logs server errors to logger.
func NewHTTPHandler(service Service, logger fw.Logger) *HTTPHandler {
	return &HTTPHandler{service: service, logger: logger}
}

// Create handles POST /{{ .Kebab }}.
func (h *HTTPHandler) Create(w http.ResponseWriter, r *http.Request) {
	var entity {{ .Pascal }}
	if err := json.NewDecoder(r.Body).Decode(&entity); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if err := h.service.Create(r.Context(), &entity); err != nil {
		h.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, entity)
}

// GetByID handles GET /{{ .Kebab }}/{id}.
func (h *HTTPHandler) GetByID(w http.ResponseWriter, r *http.Request) {
	entity, err := h.service.GetByID(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "{{ .Kebab }} not found"})
		return
	}
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, entity)
}

// serverError answers 500 and logs err, unless the client cancelled the
// request.
func (h *HTTPHandler) serverError(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, context.Canceled) {
		h.logger.Error("{{ .Kebab }} request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
`

var moduleGinHTTPTmpl = `package {{ .Package }}

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/charlesonunze/fw"
	fwrouter "github.com/charlesonunze/fw/adapters/gin"
	"github.com/gin-gonic/gin"
)

// RegisterRoutes exposes the module's HTTP routes.
func (m *Module) RegisterRoutes(r gin.IRouter) {
	h := NewHTTPHandler(m.service, m.logger)
	routes := r.Group("/{{ .Kebab }}")
	routes.POST("", h.Create)
	routes.GET("/:id", h.GetByID)
}

var _ fwrouter.Module = (*Module)(nil)

// HTTPHandler serves {{ .Kebab }} requests over HTTP.
type HTTPHandler struct {
	service Service
	logger  fw.Logger
}

// NewHTTPHandler creates an HTTPHandler that logs server errors to logger.
func NewHTTPHandler(service Service, logger fw.Logger) *HTTPHandler {
	return &HTTPHandler{service: service, logger: logger}
}

// Create handles POST /{{ .Kebab }}.
func (h *HTTPHandler) Create(c *gin.Context) {
	var entity {{ .Pascal }}
	if err := json.NewDecoder(c.Request.Body).Decode(&entity); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body too large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return
	}
	if err := h.service.Create(c.Request.Context(), &entity); err != nil {
		h.serverError(c, err)
		return
	}
	c.JSON(http.StatusCreated, entity)
}

// GetByID handles GET /{{ .Kebab }}/:id.
func (h *HTTPHandler) GetByID(c *gin.Context) {
	entity, err := h.service.GetByID(c.Request.Context(), c.Param("id"))
	if errors.Is(err, ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "{{ .Kebab }} not found"})
		return
	}
	if err != nil {
		h.serverError(c, err)
		return
	}
	c.JSON(http.StatusOK, entity)
}

// serverError answers 500 and logs err, unless the client cancelled the
// request.
func (h *HTTPHandler) serverError(c *gin.Context, err error) {
	if !errors.Is(err, context.Canceled) {
		h.logger.Error("{{ .Kebab }} request failed", "method", c.Request.Method, "path", c.Request.URL.Path, "error", err)
	}
	c.JSON(http.StatusInternalServerError, gin.H{"error": "internal server error"})
}
`

var moduleGRPCTmpl = `package {{ .Package }}

import (
	"context"
	"errors"

	"github.com/charlesonunze/fw"
	fwgrpc "github.com/charlesonunze/fw/transport/grpc"
	{{ .Package }}pb "{{ .ModulePath }}/internal/modules/{{ .Dir }}/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RegisterGRPC exposes the module's gRPC service.
func (m *Module) RegisterGRPC(server *grpc.Server) {
	{{ .Package }}pb.Register{{ .Pascal }}ServiceServer(server, NewGRPCHandler(m.service, m.logger))
}

var _ fwgrpc.Module = (*Module)(nil)

// GRPCHandler serves {{ .Kebab }} requests over gRPC.
type GRPCHandler struct {
	{{ .Package }}pb.Unimplemented{{ .Pascal }}ServiceServer
	service Service
	logger  fw.Logger
}

// NewGRPCHandler creates a GRPCHandler that logs server errors to logger.
func NewGRPCHandler(service Service, logger fw.Logger) *GRPCHandler {
	return &GRPCHandler{service: service, logger: logger}
}

// Create{{ .Pascal }} handles the Create{{ .Pascal }} RPC.
func (h *GRPCHandler) Create{{ .Pascal }}(
	ctx context.Context,
	_ *{{ .Package }}pb.Create{{ .Pascal }}Request,
) (*{{ .Package }}pb.Create{{ .Pascal }}Response, error) {
	var entity {{ .Pascal }}
	if err := h.service.Create(ctx, &entity); err != nil {
		return nil, h.statusError("Create{{ .Pascal }}", err)
	}
	return &{{ .Package }}pb.Create{{ .Pascal }}Response{Id: entity.ID}, nil
}

// Get{{ .Pascal }} handles the Get{{ .Pascal }} RPC.
func (h *GRPCHandler) Get{{ .Pascal }}(
	ctx context.Context,
	request *{{ .Package }}pb.Get{{ .Pascal }}Request,
) (*{{ .Package }}pb.Get{{ .Pascal }}Response, error) {
	entity, err := h.service.GetByID(ctx, request.GetId())
	if err != nil {
		return nil, h.statusError("Get{{ .Pascal }}", err)
	}
	return &{{ .Package }}pb.Get{{ .Pascal }}Response{Id: entity.ID}, nil
}

// statusError maps err to a gRPC status, and logs the errors that become
// codes.Internal.
func (h *GRPCHandler) statusError(method string, err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return status.Error(codes.NotFound, "{{ .Kebab }} not found")
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	}
	h.logger.Error("{{ .Kebab }} request failed", "method", method, "error", err)
	return status.Error(codes.Internal, "internal server error")
}
`

var moduleWiringTmpl = `package {{ .Package }}

import (
	"context"

	"github.com/charlesonunze/fw"
)

// Name identifies the {{ .Kebab }} module. Modules that depend on it list it
// in Imports.
const Name fw.ModuleName = "{{ .Kebab }}"

// Module owns the {{ .Kebab }} domain. Its transports, in files of their own,
// build their handlers from the service and logger it keeps.
type Module struct {
	service Service
	logger  fw.Logger
}

// New creates a {{ .Kebab }} module.
func New() *Module {
	return &Module{}
}

// Name returns the module name.
func (m *Module) Name() fw.ModuleName { return Name }

// Imports declares this module's direct dependencies.
func (m *Module) Imports() []fw.ModuleName { return nil }

// Register builds the module's service and exposes it to the app.
func (m *Module) Register(deps *fw.Deps) error {
	m.logger = deps.Logger
	m.service = NewService(NewMemoryRepository())
	return deps.Services.Register(m.service, fw.As[Service]())
}

// Init completes wiring that needs the services of imported modules, which
// deps resolves here. This module needs none yet.
func (m *Module) Init(context.Context, *fw.Deps) error { return nil }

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
