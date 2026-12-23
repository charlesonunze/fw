package chi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/charlesonunze/fw"
	fwhttp "github.com/charlesonunze/fw/transport/http"
	chi "github.com/go-chi/chi/v5"
)

var _ fwhttp.RouteChecker = (*Adapter)(nil)

type nativeModule struct {
	routes func(chi.Router)
}

func (*nativeModule) Name() fw.ModuleName                  { return "users" }
func (*nativeModule) Imports() []fw.ModuleName             { return nil }
func (*nativeModule) Register(*fw.Deps) error              { return nil }
func (*nativeModule) Init(context.Context, *fw.Deps) error { return nil }
func (*nativeModule) Health(context.Context) error         { return nil }
func (*nativeModule) Close() error                         { return nil }
func (m *nativeModule) RegisterRoutes(r chi.Router)        { m.routes(r) }

func TestRegisterNativeModules(t *testing.T) {
	adapter := NewAdapter(chi.NewRouter())
	module := &nativeModule{routes: func(r chi.Router) {
		r.Route("/teams/{team}", func(r chi.Router) {
			r.Get("/users/{id}", func(w http.ResponseWriter, req *http.Request) {
				if chi.URLParam(req, "team") != "core" || chi.URLParam(req, "id") != "42" {
					t.Error("missing native route parameters")
				}
				w.WriteHeader(http.StatusNoContent)
			})
		})
	}}
	if err := adapter.RegisterModules([]fw.Module{module}); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	adapter.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/teams/core/users/42", nil))
	if response.Code != http.StatusNoContent {
		t.Errorf("GET /teams/core/users/42 = %d, want %d", response.Code, http.StatusNoContent)
	}
}

type foreignModule struct{ nativeModule }

func (*foreignModule) RegisterRoutes(*http.ServeMux) {}

type backgroundModule struct{ fw.Module }

func TestRegisterModulesRejectsMismatchBeforeMutatingRouter(t *testing.T) {
	router := chi.NewRouter()
	valid := &nativeModule{routes: func(chi.Router) { t.Fatal("registered before validation finished") }}
	err := NewAdapter(router).RegisterModules([]fw.Module{valid, &foreignModule{}})
	if err == nil || !strings.Contains(err.Error(), "users") || !strings.Contains(err.Error(), "chi.Router") {
		t.Fatalf("RegisterModules() = %v, want named router mismatch", err)
	}
	if len(router.Routes()) != 0 {
		t.Fatal("mismatch mutated routes")
	}
	if err := NewAdapter(router).RegisterModules([]fw.Module{&backgroundModule{}}); err != nil {
		t.Fatalf("background module: %v", err)
	}
}

func TestRegisterModulesRequiresRouter(t *testing.T) {
	for _, adapter := range []*Adapter{nil, {}, NewAdapter(nil)} {
		if err := adapter.RegisterModules(nil); err == nil {
			t.Fatal("missing router accepted")
		}
	}
}

var _ Module = (*nativeModule)(nil)

func TestServeHTTPPopulatesMatchedRequestPattern(t *testing.T) {
	var handlerPattern string
	rawRouter := chi.NewRouter()
	rawRouter.Get("/users/{userID}", func(w http.ResponseWriter, r *http.Request) {
		handlerPattern = r.Pattern
		w.WriteHeader(http.StatusNoContent)
	})
	router := NewAdapter(rawRouter)
	request := httptest.NewRequest(http.MethodGet, "/users/42", nil)

	router.ServeHTTP(httptest.NewRecorder(), request)

	const want = "/users/{userID}"
	if handlerPattern != want {
		t.Fatalf("handler request pattern = %q, want %q", handlerPattern, want)
	}
	if request.Pattern != want {
		t.Fatalf("outer request pattern = %q, want %q", request.Pattern, want)
	}
}

func TestServeHTTPPopulatesGroupedRoutePatternWhenMiddlewareShortCircuits(t *testing.T) {
	rawRouter := chi.NewRouter()
	router := NewAdapter(rawRouter)
	group := chi.NewRouter()
	group.Use(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		})
	})
	group.Get("/users/{userID}", func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler ran after middleware short-circuited")
	})
	rawRouter.Mount("/api", group)
	request := httptest.NewRequest(http.MethodGet, "/api/users/42", nil)
	recorder := httptest.NewRecorder()

	router.ServeHTTP(recorder, request)

	const want = "/api/users/{userID}"
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if request.Pattern != want {
		t.Fatalf("outer request pattern = %q, want %q", request.Pattern, want)
	}
}

func TestServeHTTPPopulatesRoutePatternWhenRootMiddlewareShortCircuits(t *testing.T) {
	rawRouter := chi.NewRouter()
	router := NewAdapter(rawRouter)
	rawRouter.Use(func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		})
	})
	rawRouter.Get("/users/{userID}", func(http.ResponseWriter, *http.Request) {
		t.Fatal("handler ran after middleware short-circuited")
	})
	request := httptest.NewRequest(http.MethodGet, "/users/42", nil)
	recorder := httptest.NewRecorder()

	router.ServeHTTP(recorder, request)

	const want = "/users/{userID}"
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
	if request.Pattern != want {
		t.Fatalf("outer request pattern = %q, want %q", request.Pattern, want)
	}
}

func TestServeHTTPPopulatesMountedRoutePattern(t *testing.T) {
	rawRouter := chi.NewRouter()
	router := NewAdapter(rawRouter)
	mounted := chi.NewRouter()
	mounted.Get("/users/{userID}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	rawRouter.Mount("/api", mounted)
	request := httptest.NewRequest(http.MethodGet, "/api/users/42", nil)

	router.ServeHTTP(httptest.NewRecorder(), request)

	const want = "/api/users/{userID}"
	if request.Pattern != want {
		t.Fatalf("outer request pattern = %q, want %q", request.Pattern, want)
	}
}

func TestServeHTTPPreservesPatternWhenNoChiRouteMatches(t *testing.T) {
	router := NewAdapter(chi.NewRouter())
	request := httptest.NewRequest(http.MethodGet, "/missing", nil)
	request.Pattern = "/fallback/"

	router.ServeHTTP(httptest.NewRecorder(), request)

	if request.Pattern != "/fallback/" {
		t.Fatalf("outer request pattern = %q, want preserved fallback pattern", request.Pattern)
	}
}

func TestRouteParametersOutliveTheRequest(t *testing.T) {
	router := chi.NewRouter()
	var requests []*http.Request
	router.Get("/users/{userID}", func(_ http.ResponseWriter, r *http.Request) { requests = append(requests, r) })
	adapter := NewAdapter(router)
	for _, id := range []string{"1", "2"} {
		adapter.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/"+id, nil))
	}
	for i, want := range []string{"1", "2"} {
		if got := chi.URLParam(requests[i], "userID"); got != want {
			t.Errorf("userID of request %s after it ended = %q", want, got)
		}
	}
}

func transportDeps(modules ...fw.Module) fw.TransportDeps {
	return fw.TransportDeps{
		Modules: modules,
		Logger:  slog.New(slog.DiscardHandler),
		Health: func(context.Context) fw.HealthReport {
			return fw.HealthReport{Healthy: true}
		},
	}
}

// The same message is expected from the gin adapter's tests.
const healthRouteConflict = "http route GET /health/live conflicts with the liveness endpoint; " +
	"move the route or set fwhttp.Config.Health.LivePath"

func noContent(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

// runTransport runs a prepared transport until the test ends and returns its
// base URL and a client whose connections close before the transport stops.
func runTransport(t *testing.T, transport *fwhttp.Transport) (string, *http.Client) {
	t.Helper()
	runDone := make(chan error, 1)
	go func() { runDone <- transport.Run(context.Background()) }()
	t.Cleanup(func() {
		if err := transport.Stop(context.Background()); err != nil {
			t.Errorf("Stop() error = %v", err)
		}
		if err := <-runDone; err != nil {
			t.Errorf("Run() error = %v", err)
		}
	})
	client := &http.Client{Timeout: 2 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	return "http://" + transport.Addr().String(), client
}

func TestHasRouteMatchesPatternsExactly(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/health/live", noContent)
	router.Route("/api", func(r chi.Router) { r.Post("/items/{id}", noContent) })
	router.Get("/files/*", noContent)
	adapter := NewAdapter(router)

	for _, tt := range []struct {
		method, pattern string
		want            bool
	}{
		{http.MethodGet, "/health/live", true},
		{http.MethodPost, "/health/live", false},
		{http.MethodGet, "/health/live/", false},
		{http.MethodPost, "/api/items/{id}", true},
		{http.MethodPost, "/api/items/42", false},
		{http.MethodGet, "/files/*", true},
		{http.MethodGet, "/files/readme", false},
	} {
		if got := adapter.HasRoute(tt.method, tt.pattern); got != tt.want {
			t.Errorf("HasRoute(%s, %s) = %v, want %v", tt.method, tt.pattern, got, tt.want)
		}
	}
	if (*Adapter)(nil).HasRoute(http.MethodGet, "/") || NewAdapter(nil).HasRoute(http.MethodGet, "/") {
		t.Fatal("HasRoute without a router reported a route")
	}
}

// A module route at a health path used to replace the health endpoint
// silently (audit probe F).
func TestTransportRejectsModuleRouteAtHealthPath(t *testing.T) {
	module := &nativeModule{routes: func(r chi.Router) { r.Get("/health/live", noContent) }}
	transport := fwhttp.New(NewAdapter(chi.NewRouter()), fwhttp.Config{Addr: "127.0.0.1:0"})
	err := transport.Prepare(context.Background(), transportDeps(module))
	if err == nil || err.Error() != healthRouteConflict {
		t.Fatalf("Prepare() error = %v, want %q", err, healthRouteConflict)
	}
}

func TestTransportServesHealthBesideCatchAllRoute(t *testing.T) {
	module := &nativeModule{routes: func(r chi.Router) { r.Get("/*", noContent) }}
	transport := fwhttp.New(NewAdapter(chi.NewRouter()), fwhttp.Config{Addr: "127.0.0.1:0"})
	if err := transport.Prepare(context.Background(), transportDeps(module)); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	baseURL, client := runTransport(t, transport)
	for path, want := range map[string]int{"/health/live": http.StatusOK, "/anything": http.StatusNoContent} {
		response, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s error = %v", path, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, response.StatusCode, want)
		}
	}
}
