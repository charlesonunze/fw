package fwgrpc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charlesonunze/fw"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	grpc_health_v1 "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// testLogger returns a logger that drops everything.
func testLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

type testModule struct {
	registrations int
}

func (*testModule) Name() fw.ModuleName                  { return "user" }
func (*testModule) Imports() []fw.ModuleName             { return nil }
func (*testModule) Register(*fw.Deps) error              { return nil }
func (*testModule) Init(context.Context, *fw.Deps) error { return nil }
func (*testModule) Health(context.Context) error         { return nil }
func (*testModule) Close() error                         { return nil }
func (m *testModule) RegisterGRPC(*grpc.Server)          { m.registrations++ }

func testDeps(modules ...fw.Module) fw.TransportDeps {
	return fw.TransportDeps{
		Modules: modules,
		Logger:  testLogger(),
		Health: func(context.Context) fw.HealthReport {
			return fw.HealthReport{Healthy: true, Modules: map[string]bool{}}
		},
	}
}

func TestPrepareUsesDefaultsAndRegistersGRPCModules(t *testing.T) {
	module := &testModule{}
	transport := New(Config{Addr: "127.0.0.1:0"})
	if err := transport.Prepare(context.Background(), testDeps(module)); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	if transport.Name() != defaultName {
		t.Fatalf("Name() = %q, want %q", transport.Name(), defaultName)
	}
	if module.registrations != 1 {
		t.Fatalf("gRPC registrations = %d, want 1", module.registrations)
	}
	if _, ok := transport.server.GetServiceInfo()[healthServiceName]; !ok {
		t.Fatal("gRPC health service was not registered")
	}
}

func TestAddrReportsBoundAddress(t *testing.T) {
	transport := New(Config{Addr: "127.0.0.1:0"})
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

func TestPreparePreservesConfiguredServerAndHealthService(t *testing.T) {
	server := grpc.NewServer()
	customHealth := health.NewServer()
	customHealth.SetServingStatus("", grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	grpc_health_v1.RegisterHealthServer(server, customHealth)

	transport := New(Config{Name: "internal-grpc", Addr: "127.0.0.1:0", Server: server})
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	t.Cleanup(func() { _ = transport.Stop(context.Background()) })

	if transport.Name() != "internal-grpc" || transport.server != server {
		t.Fatalf("configured server was not preserved: name=%q server=%p", transport.Name(), transport.server)
	}
	response, err := customHealth.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("custom Check() error = %v", err)
	}
	if response.GetStatus() != grpc_health_v1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("custom Check() status = %s, want NOT_SERVING", response.GetStatus())
	}
}

func TestPrepareBindFailureDoesNotMutateServer(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer occupied.Close()

	server := grpc.NewServer()
	module := &testModule{}
	transport := New(Config{Addr: occupied.Addr().String(), Server: server})
	if err := transport.Prepare(context.Background(), testDeps(module)); err == nil {
		t.Fatal("Prepare() error = nil, want bind error")
	}
	if module.registrations != 0 {
		t.Fatalf("bind failure registered module %d times", module.registrations)
	}
	if len(server.GetServiceInfo()) != 0 {
		t.Fatalf("bind failure registered services: %v", server.GetServiceInfo())
	}
}

func TestHealthServiceReportsOverallApplicationHealth(t *testing.T) {
	var healthy atomic.Bool
	var degraded atomic.Bool
	healthy.Store(true)
	deps := testDeps()
	deps.Health = func(context.Context) fw.HealthReport {
		return fw.HealthReport{
			Healthy:  healthy.Load(),
			Degraded: degraded.Load(),
			Modules:  map[string]bool{"user": healthy.Load()},
		}
	}

	transport := New(Config{Addr: "127.0.0.1:0"})
	if err := transport.Prepare(context.Background(), deps); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- transport.Run(context.Background()) }()

	conn, err := grpc.NewClient(
		"passthrough:///"+transport.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := grpc_health_v1.NewHealthClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	response, err := client.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if response.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("Check() status = %s, want SERVING", response.GetStatus())
	}
	list, err := client.List(ctx, &grpc_health_v1.HealthListRequest{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list.GetStatuses()) != 1 || list.GetStatuses()[""].GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("List() statuses = %+v, want only overall SERVING status", list.GetStatuses())
	}

	degraded.Store(true)
	response, err = client.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("optional degradation Check() error = %v", err)
	}
	if response.GetStatus() != grpc_health_v1.HealthCheckResponse_SERVING {
		t.Fatalf("optional degradation Check() status = %s, want SERVING", response.GetStatus())
	}

	healthy.Store(false)
	response, err = client.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("degraded Check() error = %v", err)
	}
	if response.GetStatus() != grpc_health_v1.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("degraded Check() status = %s, want NOT_SERVING", response.GetStatus())
	}
	_, err = client.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: "unknown"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("unknown service code = %s, want NotFound", status.Code(err))
	}

	watch, err := client.Watch(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Watch() error = %v", err)
	}
	if _, err = watch.Recv(); status.Code(err) != codes.Unimplemented {
		t.Fatalf("Watch().Recv() code = %s, want Unimplemented", status.Code(err))
	}

	if err := transport.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-runDone; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}

func TestStopForcesActiveRPCClosedAfterDeadline(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	server := grpc.NewServer()
	server.RegisterService(&blockingServiceDesc, &blockingServer{started: started, stopped: stopped})
	transport := New(Config{Addr: "127.0.0.1:0", Server: server})
	if err := transport.Prepare(context.Background(), testDeps()); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- transport.Run(context.Background()) }()

	conn, err := grpc.NewClient(
		"passthrough:///"+transport.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	defer conn.Close()
	rpcDone := make(chan error, 1)
	go func() {
		rpcDone <- conn.Invoke(
			context.Background(),
			"/test.Blocker/Block",
			&grpc_health_v1.HealthCheckRequest{},
			&grpc_health_v1.HealthCheckResponse{},
		)
	}()
	waitForSignal(t, started, "gRPC call")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := transport.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop() error = %v, want deadline exceeded", err)
	}
	waitForSignal(t, stopped, "forced gRPC call cancellation")
	if err := <-runDone; err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	select {
	case <-rpcDone:
	case <-time.After(time.Second):
		t.Fatal("gRPC client remained blocked after forced stop")
	}
}

func TestTransportRejectsInvalidLifecycleCalls(t *testing.T) {
	transport := New(Config{})
	if err := transport.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "not prepared") {
		t.Fatalf("Run() error = %v, want not prepared error", err)
	}
	//lint:ignore SA1012 verifies the transport's public nil-context guard
	if err := transport.Stop(nil); err == nil || !strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("Stop(nil) error = %v, want nil context error", err)
	}

	deps := testDeps()
	deps.Health = nil
	if err := transport.Prepare(context.Background(), deps); err == nil || !strings.Contains(err.Error(), "health evaluator") {
		t.Fatalf("Prepare() error = %v, want health evaluator error", err)
	}
}

type blocker interface {
	Block(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error)
}

type blockingServer struct {
	started  chan struct{}
	stopped  chan struct{}
	stopOnce sync.Once
}

func (s *blockingServer) Block(
	ctx context.Context,
	_ *grpc_health_v1.HealthCheckRequest,
) (*grpc_health_v1.HealthCheckResponse, error) {
	close(s.started)
	<-ctx.Done()
	s.stopOnce.Do(func() { close(s.stopped) })
	return nil, ctx.Err()
}

var blockingServiceDesc = grpc.ServiceDesc{
	ServiceName: "test.Blocker",
	HandlerType: (*blocker)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Block",
			Handler: func(server any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
				request := &grpc_health_v1.HealthCheckRequest{}
				if err := decode(request); err != nil {
					return nil, err
				}
				if interceptor == nil {
					return server.(blocker).Block(ctx, request)
				}
				info := &grpc.UnaryServerInfo{Server: server, FullMethod: "/test.Blocker/Block"}
				handler := func(ctx context.Context, request any) (any, error) {
					return server.(blocker).Block(ctx, request.(*grpc_health_v1.HealthCheckRequest))
				}
				return interceptor(ctx, request, info, handler)
			},
		},
	},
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
	msg  string
	args map[string]any
}

// recordingLogger is a slog.Handler that records errors, with the
// attributes added through With.
type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
	// root and attrs are set on the handlers WithAttrs returns, which
	// record into root.
	root  *recordingLogger
	attrs []slog.Attr
}

func (*recordingLogger) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelError
}

func (l *recordingLogger) Handle(_ context.Context, record slog.Record) error {
	args := make(map[string]any, len(l.attrs)+record.NumAttrs())
	for _, attr := range l.attrs {
		args[attr.Key] = attr.Value.Any()
	}
	record.Attrs(func(attr slog.Attr) bool {
		args[attr.Key] = attr.Value.Any()
		return true
	})
	root := l.recorder()
	root.mu.Lock()
	root.entries = append(root.entries, logEntry{msg: record.Message, args: args})
	root.mu.Unlock()
	return nil
}

func (l *recordingLogger) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &recordingLogger{root: l.recorder(), attrs: append(slices.Clip(l.attrs), attrs...)}
}

func (l *recordingLogger) WithGroup(string) slog.Handler { return l }

// recorder returns the recordingLogger that keeps the entries.
func (l *recordingLogger) recorder() *recordingLogger {
	if l.root != nil {
		return l.root
	}
	return l
}

func (l *recordingLogger) snapshot() []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]logEntry(nil), l.entries...)
}

// panickingHealthServer stands in for an application service whose handlers
// panic. List still works, to show that the server keeps serving.
type panickingHealthServer struct {
	grpc_health_v1.UnimplementedHealthServer
}

func (panickingHealthServer) Check(context.Context, *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	panic("boom in unary handler")
}

func (panickingHealthServer) Watch(*grpc_health_v1.HealthCheckRequest, grpc.ServerStreamingServer[grpc_health_v1.HealthCheckResponse]) error {
	panic("boom in stream handler")
}

func (panickingHealthServer) List(context.Context, *grpc_health_v1.HealthListRequest) (*grpc_health_v1.HealthListResponse, error) {
	return &grpc_health_v1.HealthListResponse{}, nil
}

type panickingModule struct{ testModule }

func (*panickingModule) RegisterGRPC(server *grpc.Server) {
	grpc_health_v1.RegisterHealthServer(server, panickingHealthServer{})
}

// serveTransport prepares and runs transport, and stops it when the test ends.
func serveTransport(t *testing.T, transport *Transport, deps fw.TransportDeps) *grpc.ClientConn {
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
	conn, err := grpc.NewClient(
		"passthrough:///"+transport.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// A panic in an RPC handler used to end the process (audit probe E).
func TestRecoversPanicsInRPCHandlers(t *testing.T) {
	logger := &recordingLogger{}
	deps := testDeps(&panickingModule{})
	deps.Logger = slog.New(logger)
	conn := serveTransport(t, New(Config{Addr: "127.0.0.1:0"}), deps)
	client := grpc_health_v1.NewHealthClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err := client.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	if status.Code(err) != codes.Internal || strings.Contains(err.Error(), "boom") {
		t.Fatalf("unary panic error = %v, want codes.Internal without the panic value", err)
	}
	watch, err := client.Watch(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Watch() error = %v", err)
	}
	if _, err := watch.Recv(); status.Code(err) != codes.Internal || strings.Contains(err.Error(), "boom") {
		t.Fatalf("stream panic error = %v, want codes.Internal without the panic value", err)
	}
	if _, err := client.List(ctx, &grpc_health_v1.HealthListRequest{}); err != nil {
		t.Fatalf("List() after panics error = %v, want the server still serving", err)
	}

	entries := logger.snapshot()
	if len(entries) != 2 {
		t.Fatalf("error logs = %+v, want one per panic", entries)
	}
	for i, method := range []string{"/grpc.health.v1.Health/Check", "/grpc.health.v1.Health/Watch"} {
		entry := entries[i]
		var panicErr *fw.PanicError
		err, _ := entry.args["error"].(error)
		if entry.msg != "recovered panic" || entry.args["method"] != method || entry.args["transport"] != defaultName ||
			!errors.As(err, &panicErr) || !strings.Contains(fmt.Sprint(entry.args["stack"]), "grpc_test.go") {
			t.Fatalf("log %d = %+v, want a recovered panic for %s with its stack", i, entry, method)
		}
	}
}

// A Config.Server built by hand recovers panics with the exported
// interceptors, as the server the transport builds does.
func TestRecoveryInterceptorsOnAServerBuiltByHand(t *testing.T) {
	logger := &recordingLogger{}
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(UnaryRecovery(slog.New(logger))),
		grpc.ChainStreamInterceptor(StreamRecovery(slog.New(logger))),
	)
	conn := serveTransport(t, New(Config{Addr: "127.0.0.1:0", Server: server}), testDeps(&panickingModule{}))
	client := grpc_health_v1.NewHealthClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if _, err := client.Check(ctx, &grpc_health_v1.HealthCheckRequest{}); status.Code(err) != codes.Internal {
		t.Fatalf("unary panic error = %v, want codes.Internal", err)
	}
	watch, err := client.Watch(ctx, &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Watch() error = %v", err)
	}
	if _, err := watch.Recv(); status.Code(err) != codes.Internal {
		t.Fatalf("stream panic error = %v, want codes.Internal", err)
	}
	entries := logger.snapshot()
	if len(entries) != 2 || entries[0].msg != "recovered panic" ||
		entries[0].args["method"] != "/grpc.health.v1.Health/Check" || entries[1].args["method"] != "/grpc.health.v1.Health/Watch" {
		t.Fatalf("error logs = %+v, want a recovered panic for each RPC", entries)
	}
}

func TestServerOptionsApplyAfterDefaults(t *testing.T) {
	var intercepted atomic.Int64
	countCalls := func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		intercepted.Add(1)
		return handler(ctx, request)
	}
	logger := &recordingLogger{}
	deps := testDeps(&panickingModule{})
	deps.Logger = slog.New(logger)
	transport := New(Config{Addr: "127.0.0.1:0", ServerOptions: []grpc.ServerOption{
		// A plain UnaryInterceptor must not clash with the chained defaults.
		grpc.UnaryInterceptor(countCalls),
		grpc.MaxRecvMsgSize(64),
	}})
	client := grpc_health_v1.NewHealthClient(serveTransport(t, transport, deps))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if _, err := client.List(ctx, &grpc_health_v1.HealthListRequest{}); err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if intercepted.Load() != 1 {
		t.Fatalf("caller interceptor calls = %d, want 1", intercepted.Load())
	}
	large := &grpc_health_v1.HealthCheckRequest{Service: strings.Repeat("x", 100)}
	if _, err := client.Check(ctx, large); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("oversized request error = %v, want ResourceExhausted from MaxRecvMsgSize", err)
	}
	if _, err := client.Check(ctx, &grpc_health_v1.HealthCheckRequest{}); status.Code(err) != codes.Internal {
		t.Fatalf("panic with caller options error = %v, want codes.Internal from the default recovery", err)
	}
}

func TestPrepareRejectsServerWithServerOptions(t *testing.T) {
	transport := New(Config{
		Addr:          "127.0.0.1:0",
		Server:        grpc.NewServer(),
		ServerOptions: []grpc.ServerOption{grpc.MaxRecvMsgSize(64)},
	})
	err := transport.Prepare(context.Background(), testDeps())
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("Prepare() error = %v, want Server and ServerOptions rejected", err)
	}
	if transport.Addr() != nil {
		t.Fatal("rejected configuration bound a listener")
	}
}

func TestDefaultServerLimitsConcurrentStreams(t *testing.T) {
	tests := []struct {
		name    string
		options []grpc.ServerOption
		want    uint32
	}{
		{name: "default", want: defaultMaxConcurrentStreams},
		{name: "overridden", options: []grpc.ServerOption{grpc.MaxConcurrentStreams(7)}, want: 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := New(Config{Addr: "127.0.0.1:0", ServerOptions: tt.options})
			serveTransport(t, transport, testDeps())
			if got := advertisedMaxConcurrentStreams(t, transport.Addr().String()); got != tt.want {
				t.Fatalf("advertised max concurrent streams = %d, want %d", got, tt.want)
			}
		})
	}
}

// advertisedMaxConcurrentStreams reads SETTINGS_MAX_CONCURRENT_STREAMS from
// the first HTTP/2 SETTINGS frame the server at addr sends.
func advertisedMaxConcurrentStreams(t *testing.T, addr string) uint32 {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	// The HTTP/2 client preface, then an empty SETTINGS frame.
	if _, err := conn.Write(append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), 0, 0, 0, 0x4, 0, 0, 0, 0, 0)); err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 9)
	if _, err := io.ReadFull(conn, header); err != nil {
		t.Fatal(err)
	}
	if header[3] != 0x4 {
		t.Fatalf("first server frame type = %d, want SETTINGS", header[3])
	}
	payload := make([]byte, int(header[0])<<16|int(header[1])<<8|int(header[2]))
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatal(err)
	}
	for i := 0; i+6 <= len(payload); i += 6 {
		if binary.BigEndian.Uint16(payload[i:]) == 0x3 { // SETTINGS_MAX_CONCURRENT_STREAMS
			return binary.BigEndian.Uint32(payload[i+2:])
		}
	}
	t.Fatal("server SETTINGS frame does not limit concurrent streams")
	return 0
}
