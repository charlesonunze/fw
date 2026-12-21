package fwhttp

import (
	"log"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"

	"github.com/charlesonunze/fw"
)

// recoverPanics logs a panic from next with its stack and answers 500.
//
// It does not wrap the ResponseWriter, so handlers keep http.Flusher,
// http.Hijacker and the other optional interfaces. In exchange it cannot tell
// whether the handler had started its response: if it had, net/http ignores
// the 500 and the client keeps what was written. An upgrade request is
// aborted instead, because its handler may have hijacked the connection.
// A panic with http.ErrAbortHandler, which aborts a response on purpose,
// passes through without being logged.
func recoverPanics(transport string, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			if recovered == http.ErrAbortHandler {
				panic(recovered)
			}
			panicErr := &fw.PanicError{Value: recovered, Stack: debug.Stack()}
			logger.Error("recovered panic",
				"transport", transport,
				"method", r.Method,
				"path", r.URL.Path,
				"error", panicErr,
				"stack", string(panicErr.Stack),
			)
			if isUpgrade(r) {
				// net/http closes the connection unless the handler took it.
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(http.StatusInternalServerError)
		}()
		next.ServeHTTP(w, r)
	})
}

// isUpgrade reports whether r asks to switch protocols, as a WebSocket
// handshake does.
func isUpgrade(r *http.Request) bool {
	for _, value := range r.Header.Values("Connection") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// limitBody caps request bodies at limit bytes; a negative limit disables the
// cap. A request that declares a larger Content-Length is rejected with 413
// before next runs, and reading past the limit fails with *http.MaxBytesError.
func limitBody(limit int64, next http.Handler) http.Handler {
	if limit < 0 {
		return next
	}
	limited := http.MaxBytesHandler(next, limit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > limit {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		limited.ServeHTTP(w, r)
	})
}

// newErrorLog routes net/http's own error messages, such as failed accepts
// and superfluous WriteHeader calls, to the application logger.
func newErrorLog(transport string, logger *slog.Logger) *log.Logger {
	return log.New(errorLogWriter{transport: transport, logger: logger}, "", 0)
}

type errorLogWriter struct {
	transport string
	logger    *slog.Logger
}

func (w errorLogWriter) Write(message []byte) (int, error) {
	w.logger.Warn("http server error", "transport", w.transport, "error", strings.TrimSpace(string(message)))
	return len(message), nil
}
