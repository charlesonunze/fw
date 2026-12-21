package fw

import (
	"log/slog"
	"os"
)

// Logger is the logger fw passes to modules.
//
// Deprecated: Use *slog.Logger. Logger will be removed in v0.7.0.
type Logger = *slog.Logger

// newDefaultLogger returns the logger an App uses when Config.Logger is nil:
// JSON on stdout, at info level.
func newDefaultLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, nil))
}
