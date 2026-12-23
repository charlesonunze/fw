// Package fwhttp serves the modules of an fw application over HTTP.
//
// A [Transport] owns one HTTP server. An [Adapter] connects it to the router
// that the modules use: package adapters/chi is for chi, and adapters/gin for
// gin. Modules without routes are left alone.
//
// The transport also answers the health endpoints, recovers panics in handlers
// and limits the size of request bodies. See [Config] and [HealthConfig].
package fwhttp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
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
	// Health configures the liveness and readiness endpoints.
	Health HealthConfig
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
	logger   *slog.Logger
	listener net.Listener // nil until Prepare succeeds
	server   *http.Server
	running  bool
	stopping atomic.Bool
	stopOnce sync.Once
	stopErr  error
}

// New creates an HTTP transport using adapter and config. Network resources are
// acquired by Prepare when the application starts.
func New(adapter Adapter, config Config) *Transport {
	config.Middleware = slices.Clone(config.Middleware)
	return &Transport{config: config, adapter: adapter}
}

// Name returns the transport's operational name.
func (t *Transport) Name() string {
	return cmp.Or(t.config.Name, defaultName)
}

// Addr returns the address that the transport listens on, a *net.TCPAddr. It
// returns nil before Prepare has succeeded. Don't modify the address.
func (t *Transport) Addr() net.Addr {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.listener == nil {
		return nil
	}
	return t.listener.Addr()
}

// Prepare registers module routes, builds the handler chain, and binds the
// listener before any application runner starts.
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
	health := t.config.Health.withDefaults()
	if err := health.validate(); err != nil {
		return err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.listener != nil {
		return errors.New("http transport is already prepared")
	}

	var handler http.Handler = t.adapter
	for i, middleware := range slices.Backward(t.config.Middleware) {
		if middleware == nil {
			return fmt.Errorf("http middleware %d is nil", i)
		}
		handler = middleware(handler)
		if handler == nil {
			return fmt.Errorf("http middleware %d returned a nil handler", i)
		}
	}
	handler = limitBody(cmp.Or(t.config.MaxBodyBytes, defaultMaxBodyBytes), handler)
	handler = serveHealth(health, deps.Health, handler)
	handler = recoverPanics(t.Name(), deps.Logger, handler)

	addr := cmp.Or(t.config.Addr, defaultAddr)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on http addr %q: %w", addr, err)
	}
	defer func() {
		if t.listener == nil {
			_ = listener.Close()
		}
	}()

	if err := t.adapter.RegisterModules(deps.Modules); err != nil {
		return fmt.Errorf("register http modules: %w", err)
	}
	if err := checkHealthRoutes(t.adapter, health); err != nil {
		return err
	}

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

	t.logger = deps.Logger
	t.server = server
	t.listener = listener
	return nil
}

// Run serves HTTP until Stop is called or the server fails.
func (t *Transport) Run(context.Context) error {
	t.mu.Lock()
	server, listener, logger := t.server, t.listener, t.logger
	t.running = listener != nil
	t.mu.Unlock()
	if listener == nil {
		return errors.New("http transport is not prepared")
	}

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
	server, listener, logger, running := t.server, t.listener, t.logger, t.running
	t.mu.Unlock()
	if listener == nil {
		return nil
	}
	if !running {
		return closeListener(listener)
	}

	if err := server.Shutdown(ctx); err != nil {
		logger.Warn("http graceful shutdown failed, forcing close", "transport", t.Name(), "error", err)
		err = fmt.Errorf("gracefully stop http server: %w", err)
		if closeErr := server.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("force close http server: %w", closeErr))
		}
		return errors.Join(err, closeListener(listener))
	}
	logger.Info("http server stopped gracefully", "transport", t.Name())
	return closeListener(listener)
}

func closeListener(listener net.Listener) error {
	if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close http listener: %w", err)
	}
	return nil
}

var _ fw.Transport = (*Transport)(nil)
