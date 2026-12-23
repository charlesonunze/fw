package generator

import (
	"io"
	"path/filepath"
	"testing"
)

func TestGeneratedModuleSafety(t *testing.T) {
	if testing.Short() {
		t.Skip("generated module behavior tests")
	}
	t.Setenv("GOWORK", "off")
	tests := []struct {
		name, transport, router string
	}{
		{"chi", ModuleTransportHTTP, routerChi},
		{"gin", ModuleTransportHTTP, routerGin},
		{"grpc", ModuleTransportGRPC, ""},
		{"none", ModuleTransportNone, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.transport == ModuleTransportGRPC {
				if err := checkProtoTools(); err != nil {
					t.Skip(err)
				}
			}
			t.Chdir(t.TempDir())
			writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
			if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{
				Transport: tt.transport, Router: tt.router,
			}); err != nil {
				t.Fatal(err)
			}
			base := filepath.Join("internal", "modules", "user")
			writeFixture(t, filepath.Join(base, "user_repository_test.go"), generatedRepositoryTests)
			switch tt.transport {
			case ModuleTransportHTTP:
				if tt.router == routerGin {
					writeFixture(t, filepath.Join(base, "user_model.go"), "package user\n\ntype User struct {\n\tID string `json:\"id\"`\n\tEmail string `json:\"email\" binding:\"required\"`\n}\n")
				}
				writeTemplateFixture(t, filepath.Join(base, "user_http_test.go"), generatedHTTPTests, struct{ Router string }{tt.router})
			case ModuleTransportGRPC:
				writeFixture(t, filepath.Join(base, "user_grpc_test.go"), generatedGRPCTests)
			}
			if err := addLocalReplacements(io.Discard, ".", tt.router, frameworkRoot(t)); err != nil {
				t.Fatal(err)
			}
			if err := runGo(".", "mod", "tidy"); err != nil {
				t.Fatal(err)
			}
			if err := runGo(".", "test", "-race", "-count=1", "./..."); err != nil {
				t.Fatalf("generated %s module safety tests: %v", tt.name, err)
			}
		})
	}
}

const generatedRepositoryTests = `package user

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func TestMemoryRepositoryOwnsCreatedValues(t *testing.T) {
	repo := NewMemoryRepository()
	entity := &User{}
	if err := repo.Create(t.Context(), entity); err != nil { t.Fatal(err) }
	id := entity.ID
	if id == "" { t.Fatal("Create did not assign an ID") }
	entity.ID = "changed by caller"
	stored, err := repo.FindByID(t.Context(), id)
	if err != nil { t.Fatal(err) }
	if stored.ID != id {
		t.Fatalf("stored ID = %q, want %q", stored.ID, id)
	}
}

func TestMemoryRepositoryReturnsIndependentValues(t *testing.T) {
	repo := NewMemoryRepository()
	entity := &User{}
	if err := repo.Create(t.Context(), entity); err != nil { t.Fatal(err) }
	id := entity.ID
	first, err := repo.FindByID(t.Context(), id)
	if err != nil { t.Fatal(err) }
	second, err := repo.FindByID(t.Context(), id)
	if err != nil { t.Fatal(err) }
	first.ID = "changed by reader"
	stored, err := repo.FindByID(t.Context(), id)
	if err != nil { t.Fatal(err) }
	if second.ID != id || stored.ID != id || entity.ID != id {
		t.Fatalf("read mutation escaped: second=%q, stored=%q, input=%q", second.ID, stored.ID, entity.ID)
	}
}

func TestMemoryRepositoryNotFoundHasStableIdentity(t *testing.T) {
	repo := NewMemoryRepository()
	entity, err := repo.FindByID(t.Context(), "missing")
	_, other := repo.FindByID(t.Context(), "also missing")
	if entity != nil || !errors.Is(err, ErrNotFound) || !errors.Is(other, ErrNotFound) {
		t.Fatalf("FindByID = %v, %v; want nil and a stable not-found error", entity, err)
	}
}

func TestMemoryRepositoryConcurrentOwnership(t *testing.T) {
	repo := NewMemoryRepository()
	entity := &User{}
	if err := repo.Create(t.Context(), entity); err != nil { t.Fatal(err) }
	id := entity.ID
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 50 {
				value, err := repo.FindByID(t.Context(), id)
				if err != nil { t.Error(err); return }
				if value.ID != id { t.Errorf("stored ID = %q, want %q", value.ID, id); return }
				value.ID = "local change"
				created := &User{}
				if err := repo.Create(t.Context(), created); err != nil { t.Error(err); return }
				created.ID = "another local change"
			}
		})
	}
	workers.Wait()
}

func TestModuleWithoutItsService(t *testing.T) {
	module := &Module{}
	if err := module.Close(); err != nil { t.Errorf("Close after a failed Register: %v", err) }
	defer func() {
		// fw reports a check that panics as failed.
		if recover() == nil { t.Error("Health says that a module without its service is ready") }
	}()
	_ = module.Health(t.Context())
}

type resultRepository struct {
	entity *User
	err error
}

func (r *resultRepository) Create(context.Context, *User) error { return r.err }
func (r *resultRepository) FindByID(context.Context, string) (*User, error) {
	return r.entity, r.err
}

// recordingLogger is a slog.Handler that keeps what handlers log at error
// level.
type recordingLogger struct {
	mu sync.Mutex
	errors []string
}

func (*recordingLogger) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelError }
func (l *recordingLogger) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *recordingLogger) WithGroup(string) slog.Handler { return l }
func (l *recordingLogger) Handle(_ context.Context, record slog.Record) error {
	entry := record.Message
	record.Attrs(func(attr slog.Attr) bool {
		entry += " " + attr.String()
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, entry)
	return nil
}

func (l *recordingLogger) logged() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.errors...)
}

// checkLogged fails unless the logger holds one entry that mentions err, or
// none when err is nil.
func checkLogged(t *testing.T, logged []string, err error) {
	t.Helper()
	if err == nil {
		if len(logged) != 0 { t.Fatalf("logged %q, want nothing", logged) }
		return
	}
	if len(logged) != 1 || !strings.Contains(logged[0], err.Error()) {
		t.Fatalf("logged %q, want one entry with %q", logged, err)
	}
}
`

const generatedHTTPTests = `package user

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	{{- if eq .Router "gin" }}
	"github.com/gin-gonic/gin"
	{{- else }}
	"github.com/go-chi/chi/v5"
	{{- end }}
)

// serve sends request through the module's routes, with a service that uses
// repo, and returns the response and what the handler logged.
func serve(t *testing.T, repo Repository, request *http.Request) (*httptest.ResponseRecorder, []string) {
	t.Helper()
	logger := &recordingLogger{}
	module := &Module{service: NewService(repo), logger: slog.New(logger)}
	{{- if eq .Router "gin" }}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	{{- else }}
	router := chi.NewRouter()
	{{- end }}
	module.RegisterRoutes(router)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder, logger.logged()
}

func TestHTTPGetByID(t *testing.T) {
	_, missing := NewMemoryRepository().FindByID(t.Context(), "missing")
	backend := errors.New("postgres password=private")
	sameMessage := errors.New("user not found")
	tests := []struct {
		name string
		err error
		status int
		message string
		logged error
	}{
		{"success", nil, http.StatusOK, "", nil},
		{"not found", missing, http.StatusNotFound, "user not found", nil},
		{"wrapped not found", fmt.Errorf("lookup: %w", missing), http.StatusNotFound, "user not found", nil},
		{"backend failure", backend, http.StatusInternalServerError, "internal server error", backend},
		{"unrelated same message", sameMessage, http.StatusInternalServerError, "internal server error", sameMessage},
		{"canceled", fmt.Errorf("query: %w", context.Canceled), http.StatusInternalServerError, "internal server error", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &resultRepository{entity: &User{ID: "123"}, err: tt.err}
			recorder, logged := serve(t, repo, httptest.NewRequest(http.MethodGet, "/user/123", nil))
			if recorder.Code != tt.status {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tt.status, recorder.Body)
			}
			var body struct { ID, Error string }
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil { t.Fatal(err) }
			if body.Error != tt.message { t.Fatalf("error = %q, want %q", body.Error, tt.message) }
			if tt.err == nil && body.ID != "123" { t.Fatalf("ID = %q", body.ID) }
			checkLogged(t, logged, tt.logged)
		})
	}
}

func TestHTTPCreate(t *testing.T) {
	const validUser = ` + "`" + `{"email": "ada@example.com"}` + "`" + `
	t.Run("created", func(t *testing.T) {
		repo := NewMemoryRepository()
		recorder, logged := serve(t, repo, httptest.NewRequest(http.MethodPost, "/user", strings.NewReader(validUser)))
		if recorder.Code != http.StatusCreated {
			t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusCreated, recorder.Body)
		}
		var created User
		if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil { t.Fatal(err) }
		if _, err := repo.FindByID(t.Context(), created.ID); err != nil {
			t.Fatalf("created user %q isn't stored: %v", created.ID, err)
		}
		checkLogged(t, logged, nil)
	})

	backend := errors.New("postgres password=private")
	tests := []struct {
		name string
		body string
		limit int64
		err error
		status int
		message string
		logged error
	}{
		{"invalid JSON", "{", 0, nil, http.StatusBadRequest, "invalid request body", nil},
		{{- if eq .Router "gin" }}
		{"missing field", "{}", 0, nil, http.StatusBadRequest, "invalid request body", nil},
		{{- end }}
		{"too large", ` + "`" + `{"id": "` + "`" + ` + strings.Repeat("x", 64) + ` + "`" + `"}` + "`" + `, 16, nil, http.StatusRequestEntityTooLarge, "request body too large", nil},
		{"backend failure", validUser, 0, backend, http.StatusInternalServerError, "internal server error", backend},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/user", strings.NewReader(tt.body))
			if tt.limit > 0 {
				request.Body = http.MaxBytesReader(nil, request.Body, tt.limit)
			}
			recorder, logged := serve(t, &resultRepository{err: tt.err}, request)
			if recorder.Code != tt.status {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tt.status, recorder.Body)
			}
			var body struct { Error string }
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil { t.Fatal(err) }
			if body.Error != tt.message { t.Fatalf("error = %q, want %q", body.Error, tt.message) }
			checkLogged(t, logged, tt.logged)
		})
	}
}
`

const generatedGRPCTests = `package user

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	userpb "example.com/app/internal/modules/user/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGRPCGetUser(t *testing.T) {
	_, missing := NewMemoryRepository().FindByID(t.Context(), "missing")
	backend := errors.New("postgres password=private")
	sameMessage := errors.New("user not found")
	tests := []struct {
		name string
		err error
		code codes.Code
		message string
		logged error
	}{
		{"success", nil, codes.OK, "", nil},
		{"not found", missing, codes.NotFound, "user not found", nil},
		{"wrapped not found", fmt.Errorf("lookup: %w", missing), codes.NotFound, "user not found", nil},
		{"backend failure", backend, codes.Internal, "internal server error", backend},
		{"unrelated same message", sameMessage, codes.Internal, "internal server error", sameMessage},
		{"canceled", context.Canceled, codes.Canceled, "context canceled", nil},
		{"wrapped canceled", fmt.Errorf("private detail: %w", context.Canceled), codes.Canceled, "context canceled", nil},
		{"deadline", context.DeadlineExceeded, codes.DeadlineExceeded, "context deadline exceeded", nil},
		{"wrapped deadline", fmt.Errorf("private detail: %w", context.DeadlineExceeded), codes.DeadlineExceeded, "context deadline exceeded", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := &recordingLogger{}
			handler := newGRPCHandler(NewService(&resultRepository{entity: &User{ID: "123"}, err: tt.err}), slog.New(logger))
			response, err := handler.GetUser(t.Context(), &userpb.GetUserRequest{Id: "123"})
			if status.Code(err) != tt.code { t.Fatalf("code = %s, want %s; error=%v", status.Code(err), tt.code, err) }
			checkLogged(t, logger.logged(), tt.logged)
			if tt.err == nil {
				if response.GetId() != "123" { t.Fatalf("ID = %q", response.GetId()) }
				return
			}
			if response != nil { t.Fatalf("response = %v, want nil", response) }
			if got := status.Convert(err).Message(); got != tt.message {
				t.Fatalf("message = %q, want %q", got, tt.message)
			}
		})
	}
}

func TestGRPCCreateUser(t *testing.T) {
	repo := NewMemoryRepository()
	logger := &recordingLogger{}
	response, err := newGRPCHandler(NewService(repo), slog.New(logger)).CreateUser(t.Context(), &userpb.CreateUserRequest{})
	if err != nil { t.Fatal(err) }
	if _, err := repo.FindByID(t.Context(), response.GetId()); err != nil {
		t.Fatalf("created user %q isn't stored: %v", response.GetId(), err)
	}
	checkLogged(t, logger.logged(), nil)

	backend := errors.New("postgres password=private")
	handler := newGRPCHandler(NewService(&resultRepository{err: backend}), slog.New(logger))
	if _, err := handler.CreateUser(t.Context(), &userpb.CreateUserRequest{}); status.Code(err) != codes.Internal {
		t.Fatalf("code = %s, want %s; error=%v", status.Code(err), codes.Internal, err)
	}
	checkLogged(t, logger.logged(), backend)
}
`
