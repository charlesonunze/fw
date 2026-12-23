// Package fwgrpc serves the modules of an fw application over gRPC.
//
// A [Transport] owns one gRPC server. It registers the services of every module
// that is a [Module], and leaves other modules alone. It also serves gRPC's
// standard health service, which reports whether the application is ready.
package fwgrpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"

	"github.com/charlesonunze/fw"
	"google.golang.org/grpc"
)

const (
	defaultName = "grpc"
	defaultAddr = ":9999"
)

// Module is implemented by application modules that expose gRPC services.
type Module interface {
	RegisterGRPC(server *grpc.Server)
}

// Config configures a gRPC transport. Addr defaults to ":9999".
//
// When Server is nil, the transport builds one. That server recovers panics in
// RPC handlers, logging them and returning codes.Internal to the client, and
// limits each connection to 1,000 concurrent streams. ServerOptions are
// applied after those defaults, so they can add TLS credentials, interceptors
// or keepalive settings, and override the limits.
//
// A provided Server is used as it is: the transport adds nothing to it, and
// setting ServerOptions as well is an error. Give it UnaryRecovery and
// StreamRecovery to recover panics as the built server does.
type Config struct {
	Name          string
	Addr          string
	Server        *grpc.Server
	ServerOptions []grpc.ServerOption
}

// Transport owns one gRPC server runtime.
type Transport struct {
	config Config

	mu       sync.Mutex
	logger   *slog.Logger
	listener net.Listener
	address  addressSnapshot
	server   *grpc.Server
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

// New creates a gRPC transport from config. Network resources are acquired by
// Prepare when the application starts.
func New(config Config) *Transport {
	return &Transport{config: config}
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

// Prepare registers module services and application health, then binds the
// listener before any application runner starts.
func (t *Transport) Prepare(ctx context.Context, deps fw.TransportDeps) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deps.Health == nil {
		return errors.New("grpc transport requires a health evaluator")
	}
	if deps.Logger == nil {
		return errors.New("grpc transport requires a logger")
	}

	if t.config.Server != nil && len(t.config.ServerOptions) > 0 {
		return errors.New("grpc transport accepts Server or ServerOptions, not both")
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prepared {
		return errors.New("grpc transport is already prepared")
	}

	addr := t.config.Addr
	if addr == "" {
		addr = defaultAddr
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on grpc addr %q: %w", addr, err)
	}
	listenerOwned := true
	defer func() {
		if listenerOwned {
			_ = listener.Close()
		}
	}()

	server := t.config.Server
	if server == nil {
		options := append(defaultServerOptions(t.Name(), deps.Logger), t.config.ServerOptions...)
		server = grpc.NewServer(options...)
	}
	for _, module := range deps.Modules {
		if grpcModule, ok := module.(Module); ok {
			grpcModule.RegisterGRPC(server)
		}
	}
	registerHealth(server, deps.Health)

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

// Run serves gRPC until Stop is called or the server fails.
func (t *Transport) Run(context.Context) error {
	t.mu.Lock()
	if !t.prepared {
		t.mu.Unlock()
		return errors.New("grpc transport is not prepared")
	}
	t.running = true
	server := t.server
	listener := t.listener
	logger := t.logger
	t.mu.Unlock()

	logger.Info("starting grpc server", "transport", t.Name(), "addr", listener.Addr().String())
	err := server.Serve(listener)
	if t.stopping.Load() || errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return fmt.Errorf("grpc server: %w", err)
}

// Stop gracefully drains gRPC calls and force-stops the server when ctx
// expires. It is safe to call after Prepare even when Run never started.
func (t *Transport) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("grpc stop context is nil")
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
		server.Stop()
		return closeListener(listener)
	}

	done := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
		logger.Info("grpc server stopped gracefully", "transport", t.Name())
		return closeListener(listener)
	case <-ctx.Done():
		logger.Warn("grpc graceful stop timed out, forcing stop", "transport", t.Name())
		server.Stop()
		<-done
		return errors.Join(
			fmt.Errorf("gracefully stop grpc server: %w", ctx.Err()),
			closeListener(listener),
		)
	}
}

func closeListener(listener net.Listener) error {
	if listener == nil {
		return nil
	}
	if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("close grpc listener: %w", err)
	}
	return nil
}

var _ fw.Transport = (*Transport)(nil)
