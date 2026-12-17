package gin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/charlesonunze/fw"
	fwhttp "github.com/charlesonunze/fw/transport/http"
	gingonic "github.com/gin-gonic/gin"
)

var _ fwhttp.RouteChecker = (*Adapter)(nil)

type nativeModule struct {
	routes func(gingonic.IRouter)
}

func (*nativeModule) Name() fw.ModuleName                  { return "users" }
func (*nativeModule) Imports() []fw.ModuleName             { return nil }
func (*nativeModule) Register(*fw.Deps) error              { return nil }
func (*nativeModule) Init(context.Context, *fw.Deps) error { return nil }
func (*nativeModule) Health(context.Context) error         { return nil }
func (*nativeModule) Close() error                         { return nil }
func (m *nativeModule) RegisterRoutes(r gingonic.IRouter)  { m.routes(r) }

func TestNativeRoutesMiddlewareAndBinding(t *testing.T) {
	gingonic.SetMode(gingonic.TestMode)
	for _, tc := range []struct {
		name    string
		blocked bool
	}{{name: "allowed"}, {name: "blocked", blocked: true}} {
		t.Run(tc.name, func(t *testing.T) {
			engine := gingonic.New()
			var events []string
			engine.Use(func(c *gingonic.Context) {
				events = append(events, "root before")
				c.Next()
				events = append(events, "root after")
			})
			module := &nativeModule{routes: func(r gingonic.IRouter) {
				group := r.Group("/teams/:team", func(c *gingonic.Context) {
					events = append(events, "group before")
					if c.Param("team") != "core" || c.Param("id") != "42" {
						t.Errorf("native middleware parameters = %v", c.Params)
					}
					if tc.blocked {
						c.AbortWithStatus(http.StatusUnauthorized)
						return
					}
					c.Next()
					events = append(events, "group after")
				})
				group.POST("/users/:id", func(c *gingonic.Context) {
					events = append(events, "handler")
					var body struct {
						Name string `json:"name" binding:"required"`
					}
					if err := c.ShouldBindJSON(&body); err != nil {
						t.Fatal(err)
					}
					c.JSON(http.StatusCreated, gingonic.H{"id": c.Param("id"), "name": body.Name})
				})
			}}
			adapter := NewAdapter(engine)
			if err := adapter.RegisterModules([]fw.Module{module}); err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/teams/core/users/42", strings.NewReader(`{"name":"Ada"}`))
			request.Header.Set("Content-Type", "application/json")
			adapter.ServeHTTP(response, request)
			wantStatus := http.StatusCreated
			wantEvents := []string{"root before", "group before", "handler", "group after", "root after"}
			if tc.blocked {
				wantStatus = http.StatusUnauthorized
				wantEvents = []string{"root before", "group before", "root after"}
			} else if response.Body.String() != `{"id":"42","name":"Ada"}` {
				t.Errorf("body = %s", response.Body)
			}
			if response.Code != wantStatus || !reflect.DeepEqual(events, wantEvents) {
				t.Fatalf("response = %d, events = %v; want %d, %v", response.Code, events, wantStatus, wantEvents)
			}
		})
	}
}

type foreignModule struct{ nativeModule }

func (*foreignModule) RegisterRoutes(*http.ServeMux) {}

type backgroundModule struct{ fw.Module }

func TestRegisterModulesRejectsMismatchBeforeMutatingEngine(t *testing.T) {
	gingonic.SetMode(gingonic.TestMode)
	engine := gingonic.New()
	valid := &nativeModule{routes: func(gingonic.IRouter) { t.Fatal("registered before validation finished") }}
	err := NewAdapter(engine).RegisterModules([]fw.Module{valid, &foreignModule{}})
	if err == nil || !strings.Contains(err.Error(), "users") || !strings.Contains(err.Error(), "gin.IRouter") {
		t.Fatalf("RegisterModules() = %v, want named router mismatch", err)
	}
	if len(engine.Routes()) != 0 {
		t.Fatal("mismatch mutated routes")
	}
	if err := NewAdapter(engine).RegisterModules([]fw.Module{&backgroundModule{}}); err != nil {
		t.Fatalf("background module: %v", err)
	}
}

func TestRegisterHealth(t *testing.T) {
	gingonic.SetMode(gingonic.TestMode)
	adapter := NewAdapter(gingonic.New())
	adapter.RegisterHealth(
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
	)
	for path, want := range map[string]int{"/health/live": 200, "/health/ready": 503} {
		response := httptest.NewRecorder()
		adapter.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != want {
			t.Errorf("%s = %d, want %d", path, response.Code, want)
		}
	}
}

func TestRegisterModulesRequiresEngine(t *testing.T) {
	for _, adapter := range []*Adapter{nil, {}, NewAdapter(nil)} {
		if err := adapter.RegisterModules(nil); err == nil {
			t.Fatal("missing engine accepted")
		}
	}
}

var _ Module = (*nativeModule)(nil)

type nopLogger struct{}

func (nopLogger) Info(string, ...any)     {}
func (nopLogger) Error(string, ...any)    {}
func (nopLogger) Debug(string, ...any)    {}
func (nopLogger) Warn(string, ...any)     {}
func (l nopLogger) With(...any) fw.Logger { return l }

func transportDeps(modules ...fw.Module) fw.TransportDeps {
	return fw.TransportDeps{
		Modules: modules,
		Logger:  nopLogger{},
		Health: func(context.Context) fw.HealthReport {
			return fw.HealthReport{Healthy: true}
		},
	}
}

// The same message is expected from the chi adapter's tests.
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
	gingonic.SetMode(gingonic.TestMode)
	engine := gingonic.New()
	engine.GET("/health/live", gingonic.WrapF(noContent))
	engine.Group("/api").POST("/items/:id", gingonic.WrapF(noContent))
	engine.GET("/files/*path", gingonic.WrapF(noContent))
	adapter := NewAdapter(engine)

	for _, tt := range []struct {
		method, pattern string
		want            bool
	}{
		{http.MethodGet, "/health/live", true},
		{http.MethodPost, "/health/live", false},
		{http.MethodGet, "/health/live/", false},
		{http.MethodPost, "/api/items/:id", true},
		{http.MethodPost, "/api/items/42", false},
		{http.MethodGet, "/files/*path", true},
		{http.MethodGet, "/files/readme", false},
	} {
		if got := adapter.HasRoute(tt.method, tt.pattern); got != tt.want {
			t.Errorf("HasRoute(%s, %s) = %v, want %v", tt.method, tt.pattern, got, tt.want)
		}
	}
	if (*Adapter)(nil).HasRoute(http.MethodGet, "/") || NewAdapter(nil).HasRoute(http.MethodGet, "/") {
		t.Fatal("HasRoute without an engine reported a route")
	}
}

// A module route at a health path used to make gin panic when the transport
// registered its health endpoints (audit probe F).
func TestTransportRejectsModuleRouteAtHealthPath(t *testing.T) {
	gingonic.SetMode(gingonic.TestMode)
	module := &nativeModule{routes: func(r gingonic.IRouter) { r.GET("/health/live", gingonic.WrapF(noContent)) }}
	transport := fwhttp.New(NewAdapter(gingonic.New()), fwhttp.Config{Addr: "127.0.0.1:0"})
	err := transport.Prepare(context.Background(), transportDeps(module))
	if err == nil || err.Error() != healthRouteConflict {
		t.Fatalf("Prepare() error = %v, want %q", err, healthRouteConflict)
	}
}

func TestTransportServesHealthBesideCatchAllRoute(t *testing.T) {
	gingonic.SetMode(gingonic.TestMode)
	module := &nativeModule{routes: func(r gingonic.IRouter) { r.GET("/*path", gingonic.WrapF(noContent)) }}
	transport := fwhttp.New(NewAdapter(gingonic.New()), fwhttp.Config{Addr: "127.0.0.1:0"})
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
