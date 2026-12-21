package fwgrpc

import (
	"context"
	"log/slog"
	"runtime/debug"

	"github.com/charlesonunze/fw"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// defaultMaxConcurrentStreams bounds the streams one client connection can
// keep open at once. grpc-go's own default is unlimited.
const defaultMaxConcurrentStreams = 1000

// defaultServerOptions are applied when the transport builds the server,
// ahead of Config.ServerOptions so those can override the limits. The
// interceptors are chained, so they never conflict with interceptors the
// caller installs.
func defaultServerOptions(transport string, logger *slog.Logger) []grpc.ServerOption {
	logger = logger.With("transport", transport)
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(UnaryRecovery(logger)),
		grpc.ChainStreamInterceptor(StreamRecovery(logger)),
		grpc.MaxConcurrentStreams(defaultMaxConcurrentStreams),
	}
}

// UnaryRecovery returns an interceptor that recovers a panic in a unary RPC
// handler. It logs the panic to logger with its stack, and sends the client
// codes.Internal without the panic value. The server the transport builds
// uses it; add it to a Config.Server you build yourself:
//
//	grpc.NewServer(grpc.ChainUnaryInterceptor(fwgrpc.UnaryRecovery(logger)))
func UnaryRecovery(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (response any, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = recoveredPanic(logger, info.FullMethod, recovered)
			}
		}()
		return handler(ctx, request)
	}
}

// StreamRecovery is UnaryRecovery for streaming RPCs:
//
//	grpc.NewServer(grpc.ChainStreamInterceptor(fwgrpc.StreamRecovery(logger)))
func StreamRecovery(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(server any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				err = recoveredPanic(logger, info.FullMethod, recovered)
			}
		}()
		return handler(server, stream)
	}
}

// recoveredPanic logs a panic recovered from an RPC handler and returns the
// status sent to the client, which never includes the panic value. It must be
// called from the deferred function that recovered the panic, so the stack
// still includes the panicking frames.
func recoveredPanic(logger *slog.Logger, method string, recovered any) error {
	panicErr := &fw.PanicError{Value: recovered, Stack: debug.Stack()}
	logger.Error("recovered panic",
		"method", method,
		"error", panicErr,
		"stack", string(panicErr.Stack),
	)
	return status.Error(codes.Internal, "internal error")
}
