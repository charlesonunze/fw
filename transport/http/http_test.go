package fwhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charlesonunze/fw"
)

// testLogger returns a logger that drops everything.
func testLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

type testRouter struct {
	mu               sync.RWMutex
	routes           map[string]http.HandlerFunc
	fallback         http.Handler
	healthRegistered bool
}

func newTestRouter() *testRouter {
	return &testRouter{routes: make(map[string]http.HandlerFunc)}
}

func (r *testRouter) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	r.mu.RLock()
	handler := r.routes[request.Method+" "+request.URL.Path]
	fallback := r.fallback
	r.mu.RUnlock()
	if handler != nil {
		handler(w, request)
		return
	}
	if fallback != nil {
		fallback.ServeHTTP(w, request)
		return
	}
	http.NotFound(w, request)
}

func (r *testRouter) add(method, path string, handler http.HandlerFunc) {
	r.mu.Lock()
	r.routes[method+" "+path] = handler
	r.mu.Unlock()
}

func (r *testRouter) Get(path string, handler http.HandlerFunc) { r.add(http.MethodGet, path, handler) }
func (r *testRouter) RegisterModules(modules []fw.Module) error {
	return RegisterModules(modules, r)
}
func (r *testRouter) RegisterHealth(http.HandlerFunc, http.HandlerFunc) {
	r.mu.Lock()
	r.healthRegistered = true
	r.mu.Unlock()
}

// checkingRouter is a testRouter that implements RouteChecker.
type checkingRouter struct{ *testRouter }

func (r checkingRouter) HasRoute(method, pattern string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.routes[method+" "+pattern]
	return ok
}

type testModule struct {
	registrations int
}

func (*testModule) Name() fw.ModuleName                  { return "todo" }
func (*testModule) Imports() []fw.ModuleName             { return nil }
func (*testModule) Register(*fw.Deps) error              { return nil }
func (*testModule) Init(context.Context, *fw.Deps) error { return nil }
func (*testModule) Health(context.Context) error         { return nil }
func (*testModule) Close() error                         { return nil }
func (m *testModule) RegisterRoutes(*testRouter)         { m.registrations++ }

func testDeps(modules ...fw.Module) fw.TransportDeps {
	return fw.TransportDeps{
		Modules: modules,
		Logger:  testLogger(),
		Health: func(context.Context) fw.HealthReport {
			return fw.HealthReport{Healthy: true, Modules: map[string]bool{}}
		},
	}
}

func TestPrepareUsesDefaultsAndRegistersHTTPModules(t *testing.T) {
	module := &testModule{}
	router := newTestRouter()
	transport := New(router, Config{Addr: "127.0.0.1:0"})
	if err := transport.Prepare(context.Background(), testDeps(module)); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	if module.registrations != 1 {
		t.Fatalf("route registrations = %d, want 1", module.registrations)
	}
	if router.healthRegistered {
		t.Fatal("Prepare called the deprecated Adapter.RegisterHealth")
	}
	if transport.Name() != defaultName {
		t.Fatalf("Name() = %q, want %q", transport.Name(), defaultName)
	}
	if transport.server.ReadHeaderTimeout != defaultReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout = %s, want %s", transport.server.ReadHeaderTimeout, defaultReadHeaderTimeout)
	}
	if transport.server.IdleTimeout != defaultIdleTimeout {
		t.Fatalf("IdleTimeout = %s, want %s", transport.server.IdleTimeout, defaultIdleTimeout)
	}
	if transport.server.ReadTimeout != defaultReadTimeout {
		t.Fatalf("ReadTimeout = %s, want %s", transport.server.ReadTimeout, defaultReadTimeout)
	}
	if transport.server.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout = %s, want unset so streaming responses are not cut short", transport.server.WriteTimeout)
	}
	if transport.server.ErrorLog == nil {
		t.Fatal("ErrorLog is nil, want net/http errors routed to the application logger")
	}
}

func TestAddrReportsBoundAddress(t *testing.T) {
	transport := New(newTestRouter(), Config{Addr: "127.0.0.1:0"})
	if address := transport.Addr(); address != nil {
		t.Fatalf("Addr() before Prepare = %v, want nil", address)
	}
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	address := transport.Addr()
	if address == nil || address.Network() != "tcp" {
		t.Fatalf("Addr() = %v, want bound TCP address", address)
	}
	_, port, err := net.SplitHostPort(address.String())
	if err != nil {
		t.Fatalf("SplitHostPort(Addr()) error = %v", err)
	}
	if port == "0" {
		t.Fatal("Addr() returned unresolved port 0")
	}
}

func TestNewCopiesMiddleware(t *testing.T) {
	first := func(next http.Handler) http.Handler { return next }
	second := func(next http.Handler) http.Handler { return next }
	middleware := []Middleware{first}

	transport := New(newTestRouter(), Config{Middleware: middleware})
	middleware[0] = second

	if reflect.ValueOf(transport.config.Middleware[0]).Pointer() != reflect.ValueOf(first).Pointer() {
		t.Fatal("New() retained the caller's middleware slice")
	}
}

func TestPreparePreservesCustomServerSettings(t *testing.T) {
	router := newTestRouter()
	server := &http.Server{ReadHeaderTimeout: time.Second, IdleTimeout: time.Minute}
	transport := New(router, Config{Addr: "127.0.0.1:0", Server: server})
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	if transport.server != server || server.Handler == nil || server.Addr != "127.0.0.1:0" {
		t.Fatalf("custom server was not configured: %+v", server)
	}
	if server.ReadHeaderTimeout != time.Second || server.IdleTimeout != time.Minute ||
		server.ReadTimeout != 0 || server.ErrorLog != nil {
		t.Fatalf("custom server settings changed: %+v", server)
	}
}

func TestPrepareRequiresAdapter(t *testing.T) {
	transport := New(nil, Config{})
	err := transport.Prepare(context.Background(), testDeps())
	if err == nil || !strings.Contains(err.Error(), "requires an adapter") {
		t.Fatalf("Prepare() error = %v, want missing adapter error", err)
	}
}

func TestPrepareBindFailureDoesNotMutateRouterOrServer(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer occupied.Close()

	router := newTestRouter()
	server := &http.Server{}
	module := &testModule{}
	transport := New(router, Config{
		Addr:   occupied.Addr().String(),
		Server: server,
	})
	if err := transport.Prepare(context.Background(), testDeps(module)); err == nil {
		t.Fatal("Prepare() error = nil, want bind error")
	}
	if module.registrations != 0 || len(router.routes) != 0 {
		t.Fatalf("bind failure registered module/routes: registrations=%d routes=%v", module.registrations, router.routes)
	}
	if server.Addr != "" || server.Handler != nil {
		t.Fatalf("bind failure mutated custom server: %+v", server)
	}
}

func TestMiddlewareOrderAndShortCircuit(t *testing.T) {
	var events []string
	record := func(name string) Middleware {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				events = append(events, "before "+name)
				next.ServeHTTP(w, request)
				events = append(events, "after "+name)
			})
		}
	}
	router := newTestRouter()
	router.fallback = http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		events = append(events, "handler")
	})
	transport := New(router, Config{
		Addr:       "127.0.0.1:0",
		Middleware: []Middleware{record("one"), record("two")},
	})
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.test/", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	transport.server.Handler.ServeHTTP(newResponseRecorder(), request)
	want := []string{"before one", "before two", "handler", "after two", "after one"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("middleware events = %v, want %v", events, want)
	}

	handlerCalled := false
	shortRouter := newTestRouter()
	shortRouter.fallback = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handlerCalled = true })
	short := New(shortRouter, Config{
		Addr: "127.0.0.1:0",
		Middleware: []Middleware{func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "blocked", http.StatusUnauthorized)
			})
		}},
	})
	if err := short.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("short-circuit Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = short.Stop(context.Background()) })
	recorder := newResponseRecorder()
	short.server.Handler.ServeHTTP(recorder, request)
	if recorder.status != http.StatusUnauthorized || handlerCalled {
		t.Fatalf("short circuit status = %d, handler called = %v", recorder.status, handlerCalled)
	}
}

func TestHealthEndpointsExposeOnlySanitizedStatus(t *testing.T) {
	router := newTestRouter()
	transport := New(router, Config{Addr: "127.0.0.1:0", Health: HealthConfig{ShowDetails: true}})
	deps := testDeps()
	deps.Health = func(context.Context) fw.HealthReport {
		return fw.HealthReport{
			Healthy:  false,
			Modules:  map[string]bool{"user": false},
			Services: map[string]bool{"postgres": false},
		}
	}
	if err := transport.Prepare(context.Background(), deps); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.test/health/ready", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	recorder := newResponseRecorder()
	transport.server.Handler.ServeHTTP(recorder, request)
	if recorder.status != http.StatusServiceUnavailable {
		t.Fatalf("readiness status = %d, want %d", recorder.status, http.StatusServiceUnavailable)
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.body, &response); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	modules, ok := response["modules"].(map[string]any)
	if !ok {
		t.Fatalf("readiness modules = %#v, want object", response["modules"])
	}
	user, ok := modules["user"].(map[string]any)
	if !ok || len(user) != 1 || user["status"] != "error" {
		t.Fatalf("readiness user status = %#v, want sanitized error status", modules["user"])
	}
	services, ok := response["services"].(map[string]any)
	if !ok {
		t.Fatalf("readiness services = %#v, want object", response["services"])
	}
	postgres, ok := services["postgres"].(map[string]any)
	if !ok || len(postgres) != 1 || postgres["status"] != "error" {
		t.Fatalf("readiness postgres status = %#v, want sanitized error status", services["postgres"])
	}
	if _, exposed := response["error"]; exposed || strings.Contains(string(recorder.body), "secret") {
		t.Fatalf("readiness response exposed error details: %s", recorder.body)
	}
}

func TestReadinessEndpointReportsOptionalFailureAsDegraded(t *testing.T) {
	handler := readinessHandler(func(context.Context) fw.HealthReport {
		return fw.HealthReport{
			Healthy:  true,
			Degraded: true,
			Modules:  map[string]bool{"todo": true},
			Services: map[string]bool{"cache": false},
		}
	}, true)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "/health/ready", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	recorder := newResponseRecorder()

	handler.ServeHTTP(recorder, request)

	if recorder.status != http.StatusOK {
		t.Fatalf("readiness status = %d, want %d", recorder.status, http.StatusOK)
	}
	var response readinessResponse
	if err := json.Unmarshal(recorder.body, &response); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if response.Status != "degraded" {
		t.Fatalf("readiness response status = %q, want degraded", response.Status)
	}
	if status := response.Services["cache"].Status; status != "error" {
		t.Fatalf("cache status = %q, want error", status)
	}
}

func TestPrepareRejectsInvalidMiddlewareBeforeRegisteringRoutes(t *testing.T) {
	tests := []struct {
		name       string
		middleware Middleware
	}{
		{name: "nil middleware"},
		{
			name: "nil handler",
			middleware: func(http.Handler) http.Handler {
				return nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := newTestRouter()
			transport := New(router, Config{
				Addr:       "127.0.0.1:0",
				Middleware: []Middleware{tt.middleware},
			})
			if err := transport.Prepare(context.Background(), testDeps(&testModule{})); err == nil {
				t.Fatal("Prepare() error = nil, want invalid middleware error")
			}
			if len(router.routes) != 0 {
				t.Fatalf("routes registered after invalid middleware: %v", router.routes)
			}
		})
	}
}

func TestStopForcesActiveRequestsClosedAfterDeadline(t *testing.T) {
	requestStarted := make(chan struct{})
	requestStopped := make(chan struct{})
	router := newTestRouter()
	router.Get("/block", func(_ http.ResponseWriter, request *http.Request) {
		close(requestStarted)
		<-request.Context().Done()
		close(requestStopped)
	})
	transport := New(router, Config{Addr: "127.0.0.1:0"})
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- transport.Run(context.Background()) }()

	clientDone := make(chan error, 1)
	client := &http.Client{Timeout: time.Second}
	go func() {
		response, requestErr := client.Get("http://" + transport.Addr().String() + "/block")
		if response != nil {
			_ = response.Body.Close()
		}
		clientDone <- requestErr
	}()
	waitForSignal(t, requestStarted, "HTTP request")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := transport.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop() error = %v, want deadline exceeded", err)
	}
	waitForSignal(t, requestStopped, "forced request cancellation")
	if err := <-runDone; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("HTTP client remained blocked after forced close")
	}
}

type responseRecorder struct {
	header http.Header
	status int
	body   []byte
}

func newResponseRecorder() *responseRecorder {
	return &responseRecorder{header: make(http.Header), status: http.StatusOK}
}

func (r *responseRecorder) Header() http.Header    { return r.header }
func (r *responseRecorder) WriteHeader(status int) { r.status = status }
func (r *responseRecorder) Write(body []byte) (int, error) {
	r.body = append(r.body, body...)
	return len(body), nil
}

func waitForSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

type logEntry struct {
	level string
	msg   string
	args  map[string]any
}

// recordingLogger is a slog.Handler that records warnings and errors.
// Attributes added through With are dropped: the tests look only at each
// call's own.
type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (*recordingLogger) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (l *recordingLogger) Handle(_ context.Context, record slog.Record) error {
	attrs := make(map[string]any, record.NumAttrs())
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()
		return true
	})
	l.mu.Lock()
	l.entries = append(l.entries, logEntry{level: strings.ToLower(record.Level.String()), msg: record.Message, args: attrs})
	l.mu.Unlock()
	return nil
}

func (l *recordingLogger) WithAttrs([]slog.Attr) slog.Handler { return l }

func (l *recordingLogger) WithGroup(string) slog.Handler { return l }

func waitForLog(t *testing.T, logger *recordingLogger, msg string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(logger.find(msg)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for log %q", msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (l *recordingLogger) find(msg string) []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var found []logEntry
	for _, entry := range l.entries {
		if entry.msg == msg {
			found = append(found, entry)
		}
	}
	return found
}

// serve prepares and runs transport and returns its base URL. The transport
// stops when the test ends.
func serve(t *testing.T, transport *Transport, deps fw.TransportDeps) string {
	t.Helper()
	if err := transport.Prepare(context.Background(), deps); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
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
	return "http://" + transport.Addr().String()
}

func TestHandlerPanicReturns500AndServerKeepsServing(t *testing.T) {
	router := newTestRouter()
	router.Get("/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	router.Get("/ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	logger := &recordingLogger{}
	deps := testDeps()
	deps.Logger = slog.New(logger)
	baseURL := serve(t, New(router, Config{Addr: "127.0.0.1:0"}), deps)
	client := &http.Client{Timeout: 2 * time.Second}

	response, err := client.Get(baseURL + "/panic")
	if err != nil {
		t.Fatalf("GET /panic error = %v, want a 500 response", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("GET /panic status = %d, want 500", response.StatusCode)
	}
	response, err = client.Get(baseURL + "/ok")
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("GET /ok after a panic = %v, %v; want the server still serving", response, err)
	}
	_ = response.Body.Close()

	entries := logger.find("recovered panic")
	if len(entries) != 1 {
		t.Fatalf("recovered panic logs = %+v, want 1", entries)
	}
	var panicErr *fw.PanicError
	err, _ = entries[0].args["error"].(error)
	if entries[0].level != "error" || entries[0].args["method"] != http.MethodGet || entries[0].args["path"] != "/panic" ||
		!errors.As(err, &panicErr) || !strings.Contains(fmt.Sprint(entries[0].args["stack"]), "http_test.go") {
		t.Fatalf("recovered panic log = %+v, want method, path, error and stack", entries[0])
	}
}

func TestErrAbortHandlerStillAbortsTheResponse(t *testing.T) {
	router := newTestRouter()
	router.Get("/abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	logger := &recordingLogger{}
	deps := testDeps()
	deps.Logger = slog.New(logger)
	baseURL := serve(t, New(router, Config{Addr: "127.0.0.1:0"}), deps)

	response, err := (&http.Client{Timeout: 2 * time.Second}).Get(baseURL + "/abort")
	if err == nil {
		_ = response.Body.Close()
		t.Fatalf("GET /abort status = %d, want the connection aborted", response.StatusCode)
	}
	if entries := logger.find("recovered panic"); len(entries) != 0 {
		t.Fatalf("recovered panic logs = %+v, want none for a deliberate abort", entries)
	}
}

func TestRequestBodyLimit(t *testing.T) {
	tests := []struct {
		name          string
		maxBodyBytes  int64
		contentLength int64 // -1 sends the body without a declared length
		bodySize      int
		wantStatus    int
		wantReadErr   bool
	}{
		{name: "default limit rejects a declared length", contentLength: defaultMaxBodyBytes + 1, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "default limit accepts a declared length", contentLength: 1024, bodySize: 1024, wantStatus: http.StatusOK},
		{name: "declared length over the limit", maxBodyBytes: 16, contentLength: 17, bodySize: 17, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "undeclared length over the limit", maxBodyBytes: 16, contentLength: -1, bodySize: 32, wantStatus: http.StatusBadRequest, wantReadErr: true},
		{name: "body within the limit", maxBodyBytes: 16, contentLength: -1, bodySize: 16, wantStatus: http.StatusOK},
		{name: "negative limit disables it", maxBodyBytes: -1, contentLength: -1, bodySize: defaultMaxBodyBytes + 1, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var readErr error
			var handled bool
			router := newTestRouter()
			router.add(http.MethodPost, "/upload", func(w http.ResponseWriter, r *http.Request) {
				handled = true
				if _, readErr = io.Copy(io.Discard, r.Body); readErr != nil {
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			transport := New(router, Config{Addr: "127.0.0.1:0", MaxBodyBytes: tt.maxBodyBytes})
			if err := transport.Prepare(context.Background(), testDeps()); err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			t.Cleanup(func() { _ = transport.Stop(context.Background()) })

			request := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(strings.Repeat("x", tt.bodySize)))
			request.ContentLength = tt.contentLength
			recorder := httptest.NewRecorder()
			transport.server.Handler.ServeHTTP(recorder, request)

			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}
			if tt.wantStatus == http.StatusRequestEntityTooLarge && handled {
				t.Fatal("handler ran for a declared length over the limit")
			}
			var maxBytesErr *http.MaxBytesError
			if got := errors.As(readErr, &maxBytesErr); got != tt.wantReadErr {
				t.Fatalf("read error = %v, want MaxBytesError: %t", readErr, tt.wantReadErr)
			}
		})
	}
}

func TestServerErrorsReachTheApplicationLogger(t *testing.T) {
	router := newTestRouter()
	router.Get("/twice", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		w.WriteHeader(http.StatusOK) // net/http reports a superfluous WriteHeader
	})
	logger := &recordingLogger{}
	deps := testDeps()
	deps.Logger = slog.New(logger)
	baseURL := serve(t, New(router, Config{Addr: "127.0.0.1:0"}), deps)

	response, err := (&http.Client{Timeout: 2 * time.Second}).Get(baseURL + "/twice")
	if err != nil {
		t.Fatalf("GET /twice error = %v", err)
	}
	_ = response.Body.Close()

	entries := logger.find("http server error")
	if len(entries) != 1 || entries[0].level != "warn" || entries[0].args["transport"] != defaultName ||
		!strings.Contains(fmt.Sprint(entries[0].args["error"]), "superfluous response.WriteHeader") {
		t.Fatalf("http server error logs = %+v, want the superfluous WriteHeader warning", entries)
	}
}

func TestUpgradeRequestPanicAbortsTheConnection(t *testing.T) {
	tests := []struct {
		name   string
		hijack bool
	}{
		{name: "before the handler takes the connection"},
		{name: "after the handler takes the connection", hijack: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := newTestRouter()
			router.Get("/ws", func(w http.ResponseWriter, _ *http.Request) {
				if tt.hijack {
					conn, buffer, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Errorf("Hijack() error = %v", err)
						return
					}
					defer conn.Close()
					_, _ = buffer.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
					_ = buffer.Flush()
				}
				panic("boom")
			})
			logger := &recordingLogger{}
			deps := testDeps()
			deps.Logger = slog.New(logger)
			baseURL := serve(t, New(router, Config{Addr: "127.0.0.1:0"}), deps)

			conn, err := net.Dial("tcp", strings.TrimPrefix(baseURL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: test\r\nConnection: keep-alive, Upgrade\r\nUpgrade: test\r\n\r\n")
			reply, err := io.ReadAll(conn)
			if err != nil {
				t.Fatalf("reading the reply: %v", err)
			}

			want := ""
			if tt.hijack {
				want = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"
			}
			if string(reply) != want {
				t.Fatalf("reply = %q, want %q and then the connection closed", reply, want)
			}
			// A handler that took the connection closes it while the panic
			// unwinds, before the recovery logs.
			waitForLog(t, logger, "recovered panic")
			// Answering 500 on a hijacked connection would log a warning
			// right after the panic.
			time.Sleep(50 * time.Millisecond)
			if entries := logger.find("recovered panic"); len(entries) != 1 {
				t.Fatalf("recovered panic logs = %+v, want 1", entries)
			}
			if entries := logger.find("http server error"); len(entries) != 0 {
				t.Fatalf("http server error logs = %+v, want none", entries)
			}
		})
	}
}

func TestCustomServerStillRecoversAndLimitsBodies(t *testing.T) {
	router := newTestRouter()
	router.Get("/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	server := &http.Server{}
	transport := New(router, Config{Addr: "127.0.0.1:0", Server: server, MaxBodyBytes: 8})
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	recorder := httptest.NewRecorder()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/panic", nil))
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("panicking route status = %d, want 500", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("more than eight bytes")))
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", recorder.Code)
	}
}

// ReadTimeout bounds reading the request, not the handler: net/http clears
// the deadline once the body is read. Streaming handlers rely on that.
func TestReadTimeoutDoesNotCancelLongHandlers(t *testing.T) {
	router := newTestRouter()
	slow := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			w.WriteHeader(http.StatusServiceUnavailable)
		case <-time.After(300 * time.Millisecond):
			_, _ = w.Write([]byte("ok"))
		}
	}
	router.Get("/slow", slow)
	router.add(http.MethodPost, "/slow", slow)
	transport := New(router, Config{Addr: "127.0.0.1:0"})
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	transport.server.ReadTimeout = 50 * time.Millisecond
	runDone := make(chan error, 1)
	go func() { runDone <- transport.Run(context.Background()) }()
	t.Cleanup(func() {
		_ = transport.Stop(context.Background())
		<-runDone
	})

	client := &http.Client{Timeout: 2 * time.Second}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		request, _ := http.NewRequest(method, "http://"+transport.Addr().String()+"/slow", strings.NewReader("body"))
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s /slow error = %v", method, err)
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatalf("%s /slow = %d %q, want 200 ok after the read timeout", method, response.StatusCode, body)
		}
	}
}

// prepareHandler prepares transport and returns its whole handler chain.
func prepareHandler(t *testing.T, transport *Transport, deps fw.TransportDeps) http.Handler {
	t.Helper()
	if err := transport.Prepare(context.Background(), deps); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })
	return transport.server.Handler
}

func serveRequest(handler http.Handler, method, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
	return recorder
}

func TestHealthEndpointsBypassMiddleware(t *testing.T) {
	router := newTestRouter()
	router.Get("/todos", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	rejectAll := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
	}
	handler := prepareHandler(t, New(router, Config{Addr: "127.0.0.1:0", Middleware: []Middleware{rejectAll}}), testDeps())

	for path, want := range map[string]int{
		"/health/live":  http.StatusOK,
		"/health/ready": http.StatusOK,
		"/todos":        http.StatusUnauthorized,
	} {
		if got := serveRequest(handler, http.MethodGet, path).Code; got != want {
			t.Errorf("GET %s = %d, want %d", path, got, want)
		}
	}
}

func TestHealthEndpointsUseConfiguredPaths(t *testing.T) {
	transport := New(newTestRouter(), Config{
		Addr:   "127.0.0.1:0",
		Health: HealthConfig{LivePath: "/livez", ReadyPath: "/readyz"},
	})
	handler := prepareHandler(t, transport, testDeps())

	for path, want := range map[string]int{
		"/livez":        http.StatusOK,
		"/readyz":       http.StatusOK,
		"/health/live":  http.StatusNotFound,
		"/health/ready": http.StatusNotFound,
	} {
		if got := serveRequest(handler, http.MethodGet, path).Code; got != want {
			t.Errorf("GET %s = %d, want %d", path, got, want)
		}
	}
}

func TestPrepareRejectsInvalidHealthPaths(t *testing.T) {
	tests := []struct {
		name   string
		health HealthConfig
		want   string
	}{
		{name: "relative live path", health: HealthConfig{LivePath: "livez"}, want: `LivePath "livez" must start with "/"`},
		{name: "relative ready path", health: HealthConfig{ReadyPath: "readyz"}, want: `ReadyPath "readyz" must start with "/"`},
		{name: "same paths", health: HealthConfig{LivePath: "/health", ReadyPath: "/health"}, want: "must differ"},
		{name: "ready path on the default live path", health: HealthConfig{ReadyPath: "/health/live"}, want: "must differ"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := New(newTestRouter(), Config{Addr: "127.0.0.1:0", Health: tt.health})
			err := transport.Prepare(context.Background(), testDeps())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Prepare() error = %v, want it to contain %q", err, tt.want)
			}
			if transport.Addr() != nil {
				t.Fatal("invalid health config bound a listener")
			}
		})
	}
}

func TestReadinessBodyHidesDetailsByDefault(t *testing.T) {
	tests := []struct {
		name       string
		report     fw.HealthReport
		wantStatus int
		wantBody   string
	}{
		{name: "ready", report: fw.HealthReport{Healthy: true}, wantStatus: http.StatusOK, wantBody: `{"status":"ok"}`},
		{name: "degraded", report: fw.HealthReport{Healthy: true, Degraded: true}, wantStatus: http.StatusOK, wantBody: `{"status":"degraded"}`},
		{name: "unready", report: fw.HealthReport{}, wantStatus: http.StatusServiceUnavailable, wantBody: `{"status":"degraded"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.report.Modules = map[string]bool{"user": tt.report.Healthy}
			tt.report.Services = map[string]bool{"postgres": !tt.report.Degraded}
			deps := testDeps()
			deps.Health = func(context.Context) fw.HealthReport { return tt.report }
			handler := prepareHandler(t, New(newTestRouter(), Config{Addr: "127.0.0.1:0"}), deps)

			response := serveRequest(handler, http.MethodGet, "/health/ready")
			if response.Code != tt.wantStatus || strings.TrimSpace(response.Body.String()) != tt.wantBody {
				t.Fatalf("readiness = %d %s, want %d %s", response.Code, response.Body, tt.wantStatus, tt.wantBody)
			}
		})
	}
}

func TestHealthEndpointsAnswerOnlyGETAndHEAD(t *testing.T) {
	transport := New(newTestRouter(), Config{Addr: "127.0.0.1:0"})
	baseURL := serve(t, transport, testDeps())
	client := &http.Client{Timeout: 2 * time.Second}

	for _, path := range []string{"/health/live", "/health/ready"} {
		response, err := client.Post(baseURL+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("POST %s error = %v", path, err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed || response.Header.Get("Allow") != "GET, HEAD" {
			t.Fatalf("POST %s = %d with Allow %q, want 405 with Allow \"GET, HEAD\"", path, response.StatusCode, response.Header.Get("Allow"))
		}

		response, err = client.Head(baseURL + path)
		if err != nil {
			t.Fatalf("HEAD %s error = %v", path, err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("HEAD %s = %d %q, want 200 application/json", path, response.StatusCode, response.Header.Get("Content-Type"))
		}
	}
}

func TestPrepareRejectsRoutesShadowedByHealthEndpoints(t *testing.T) {
	router := checkingRouter{newTestRouter()}
	router.add(http.MethodPost, "/health/ready", func(http.ResponseWriter, *http.Request) {})
	transport := New(router, Config{Addr: "127.0.0.1:0"})

	err := transport.Prepare(context.Background(), testDeps())
	want := "http route POST /health/ready conflicts with the readiness endpoint; move the route or set fwhttp.Config.Health.ReadyPath"
	if err == nil || err.Error() != want {
		t.Fatalf("Prepare() error = %v, want %q", err, want)
	}
	if transport.Addr() != nil {
		t.Fatal("conflicting routes left the listener bound")
	}

	moved := New(router, Config{Addr: "127.0.0.1:0", Health: HealthConfig{ReadyPath: "/readyz"}})
	prepareHandler(t, moved, testDeps())
}

func TestHealthEndpointsShadowRoutesOfAdaptersWithoutRouteChecker(t *testing.T) {
	router := newTestRouter()
	router.Get("/health/live", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	handler := prepareHandler(t, New(router, Config{Addr: "127.0.0.1:0"}), testDeps())

	if got := serveRequest(handler, http.MethodGet, "/health/live").Code; got != http.StatusOK {
		t.Fatalf("GET /health/live = %d, want the liveness endpoint's 200", got)
	}
}
