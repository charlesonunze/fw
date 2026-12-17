package fwhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charlesonunze/fw"
)

const (
	defaultName              = "http"
	defaultAddr              = ":8888"
	defaultReadHeaderTimeout = 5 * time.Second
	defaultReadTimeout       = time.Minute
	defaultIdleTimeout       = 2 * time.Minute
	// defaultMaxBodyBytes matches gRPC's default maximum message size.
	defaultMaxBodyBytes = 4 << 20
)

// Middleware wraps an HTTP handler.
type Middleware func(http.Handler) http.Handler

// Config configures an HTTP transport. Addr defaults to ":8888".
//
// A framework-created server allows 5 seconds to read request headers, 60
// seconds to read a whole request and 2 minutes of idle keep-alive, and writes
// net/http's own errors to the application logger. It sets no WriteTimeout,
// which would cut streaming responses short. A handler that streams a long
// request body can lift its read deadline with
// http.NewResponseController(w).SetReadDeadline(time.Time{}).
//
// When Server is provided, the transport owns its lifecycle, sets its Addr and
// Handler, and leaves all other settings unchanged.
//
// Whichever server is used, every request passes through panic recovery and
// the MaxBodyBytes limit. A panicking handler is logged with its stack and
// answered with 500; a panicking upgrade request is aborted instead.
type Config struct {
	Name       string
	Addr       string
	Server     *http.Server
	Middleware []Middleware
	// MaxBodyBytes limits request bodies. Zero means 4 MiB and a negative
	// value means no limit. A request that declares a larger Content-Length
	// gets 413 before any handler runs; reading past the limit fails with
	// *http.MaxBytesError.
	MaxBodyBytes int64
}

// Transport owns one HTTP server runtime.
type Transport struct {
	config  Config
	adapter Adapter

	mu       sync.Mutex
	logger   fw.Logger
	listener net.Listener
	address  addressSnapshot
	server   *http.Server
	prepared bool
	running  bool
	stopping atomic.Bool
	stopOnce sync.Once
	stopErr  error
}

type addressSnapshot struct {
	network string
	value   string
}

func (a addressSnapshot) Network() string { return a.network }
func (a addressSnapshot) String() string  { return a.value }

// New creates an HTTP transport using adapter and config. Network resources are
// acquired by Prepare when the application starts.
func New(adapter Adapter, config Config) *Transport {
	config.Middleware = append([]Middleware(nil), config.Middleware...)
	return &Transport{config: config, adapter: adapter}
}

// Name returns the transport's operational name.
func (t *Transport) Name() string {
	if t.config.Name != "" {
		return t.config.Name
	}
	return defaultName
}

// Addr returns an immutable snapshot of the bound network address after a
// successful Prepare. It returns nil before the transport is prepared.
func (t *Transport) Addr() net.Addr {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.address.value == "" {
		return nil
	}
	return t.address
}

// Prepare registers module and health routes, builds the middleware chain, and
// binds the listener before any application runner starts.
func (t *Transport) Prepare(ctx context.Context, deps fw.TransportDeps) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.adapter == nil {
		return errors.New("http transport requires an adapter")
	}
	if deps.Health == nil {
		return errors.New("http transport requires a health evaluator")
	}
	if deps.Logger == nil {
		return errors.New("http transport requires a logger")
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prepared {
		return errors.New("http transport is already prepared")
	}

	var handler http.Handler = t.adapter
	for i := len(t.config.Middleware) - 1; i >= 0; i-- {
		if t.config.Middleware[i] == nil {
			return fmt.Errorf("http middleware %d is nil", i)
		}
		handler = t.config.Middleware[i](handler)
		if handler == nil {
			return fmt.Errorf("http middleware %d returned a nil handler", i)
		}
	}
	maxBodyBytes := t.config.MaxBodyBytes
	if maxBodyBytes == 0 {
		maxBodyBytes = defaultMaxBodyBytes
	}
	handler = limitBody(maxBodyBytes, handler)
	handler = recoverPanics(t.Name(), deps.Logger, handler)

	addr := t.config.Addr
	if addr == "" {
		addr = defaultAddr
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on http addr %q: %w", addr, err)
	}
	listenerOwned := true
	defer func() {
		if listenerOwned {
			_ = listener.Close()
		}
	}()

	if err := t.adapter.RegisterModules(deps.Modules); err != nil {
		return fmt.Errorf("register http modules: %w", err)
	}
	t.adapter.RegisterHealth(livenessHandler(), readinessHandler(deps.Health))

	server := t.config.Server
	if server == nil {
		server = &http.Server{
			ReadHeaderTimeout: defaultReadHeaderTimeout,
			ReadTimeout:       defaultReadTimeout,
			IdleTimeout:       defaultIdleTimeout,
			ErrorLog:          newErrorLog(t.Name(), deps.Logger),
		}
	}
	server.Addr = addr
	server.Handler = handler

	t.config.Addr = addr
	t.logger = deps.Logger
	t.listener = listener
	listenerAddress := listener.Addr()
	t.address = addressSnapshot{network: listenerAddress.Network(), value: listenerAddress.String()}
	t.server = server
	t.prepared = true
	listenerOwned = false
	return nil
}

// Run serves HTTP until Stop is called or the server fails.
func (t *Transport) Run(context.Context) error {
	t.mu.Lock()
	if !t.prepared {
		t.mu.Unlock()
		return errors.New("http transport is not prepared")
	}
	t.running = true
	server := t.server
	listener := t.listener
	logger := t.logger
	t.mu.Unlock()

	logger.Info("starting http server", "transport", t.Name(), "addr", listener.Addr().String())
	err := server.Serve(listener)
	if t.stopping.Load() || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return fmt.Errorf("http server: %w", err)
}

// Stop gracefully drains HTTP requests and force-closes the server when ctx
// expires. It is safe to call after Prepare even when Run never started.
func (t *Transport) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("http stop context is nil")
	}
	t.stopOnce.Do(func() {
		t.stopErr = t.stop(ctx)
	})
	return t.stopErr
}

func (t *Transport) stop(ctx context.Context) error {
	t.stopping.Store(true)

	t.mu.Lock()
	if !t.prepared {
		t.mu.Unlock()
		return nil
	}
	server := t.server
	listener := t.listener
	running := t.running
	logger := t.logger
	t.mu.Unlock()

	if !running {
		return closeListener(listener, "http")
	}

	if err := server.Shutdown(ctx); err != nil {
		logger.Warn("http graceful shutdown failed, forcing close", "transport", t.Name(), "error", err)
		closeErr := server.Close()
		if closeErr != nil && !errors.Is(closeErr, http.ErrServerClosed) {
			closeErr = fmt.Errorf("force close http server: %w", closeErr)
		} else {
			closeErr = nil
		}
		return errors.Join(
			fmt.Errorf("gracefully stop http server: %w", err),
			closeErr,
			closeListener(listener, "http"),
		)
	}
	logger.Info("http server stopped gracefully", "transport", t.Name())
	return closeListener(listener, "http")
}

func closeListener(listener net.Listener, name string) error {
	if listener == nil {
		return nil
	}
	if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close %s listener: %w", name, err)
	}
	return nil
}

func livenessHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
}

type componentHealthStatus struct {
	Status string `json:"status"`
}

type readinessResponse struct {
	Status   string                           `json:"status"`
	Modules  map[string]componentHealthStatus `json:"modules"`
	Services map[string]componentHealthStatus `json:"services"`
}

func readinessHandler(health func(context.Context) fw.HealthReport) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		report := health(r.Context())
		response := readinessResponse{
			Status:   "ok",
			Modules:  make(map[string]componentHealthStatus, len(report.Modules)),
			Services: make(map[string]componentHealthStatus, len(report.Services)),
		}
		if !report.Healthy || report.Degraded {
			response.Status = "degraded"
		}
		for module, healthy := range report.Modules {
			status := "error"
			if healthy {
				status = "ok"
			}
			response.Modules[module] = componentHealthStatus{Status: status}
		}
		for service, healthy := range report.Services {
			status := "error"
			if healthy {
				status = "ok"
			}
			response.Services[service] = componentHealthStatus{Status: status}
		}

		w.Header().Set("Content-Type", "application/json")
		if !report.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(response)
	}
}

var _ fw.Transport = (*Transport)(nil)
