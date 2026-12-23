package fw

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
)

var errHookFailed = errors.New("hook failed")

// hookFailure makes one hook, such as "module Init", fail by returning
// errHookFailed or by panicking.
type hookFailure struct {
	hook  string
	panic bool
	// trigger makes a failing Run hook fail once the app is running.
	trigger chan struct{}
}

func (f *hookFailure) fail(hook string) error {
	if f.hook != hook {
		return nil
	}
	if f.panic {
		panic("boom")
	}
	return errHookFailed
}

func (f *hookFailure) run(ctx context.Context, hook string) error {
	if f.hook == hook {
		select {
		case <-f.trigger:
			return f.fail(hook)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

type hookScenario struct {
	events []string
	err    error
	logs   []logEntry
}

// runHookScenario starts an app with a module, application services, a
// finalizer and a transport, makes hook fail, and returns what happened.
func runHookScenario(t *testing.T, hook string, panics bool) hookScenario {
	t.Helper()
	events := &eventRecorder{}
	failure := &hookFailure{hook: hook, panic: panics, trigger: make(chan struct{})}
	logger := &logRecorder{}
	app := New(Config{
		Logger: slog.New(logger),
		Transports: []Transport{&fakeTransport{
			name:     "edge",
			recorder: events,
			prepare:  func(context.Context, TransportDeps) error { return failure.fail("transport Prepare") },
			run:      func(ctx context.Context) error { return failure.run(ctx, "transport Run") },
			stop:     func(context.Context) error { return failure.fail("transport Stop") },
		}},
	})
	app.RegisterModules(
		&fakeModule{name: "sibling", recorder: events},
		&fakeModule{
			name:     "victim",
			recorder: events,
			register: func(*Deps) error { return failure.fail("module Register") },
			init:     func(context.Context, *Deps) error { return failure.fail("module Init") },
			run:      func(ctx context.Context) error { return failure.run(ctx, "module Run") },
			stop:     func(context.Context) error { return failure.fail("module Stop") },
			close:    func() error { return failure.fail("module Close") },
		},
	)
	registerService(t, app, &fakeFinalizer{
		fakeService: fakeService{
			name:     "telemetry",
			recorder: events,
			close:    func() error { return failure.fail("finalizer Close") },
		},
		finalize: func(context.Context) error { return failure.fail("finalizer Finalize") },
	})
	registerService(t, app, &fakeService{name: "cache", recorder: events})
	registerService(t, app, &fakeService{
		name:     "database",
		recorder: events,
		run:      func(ctx context.Context) error { return failure.run(ctx, "service Run") },
		stop:     func(context.Context) error { return failure.fail("service Stop") },
		close:    func() error { return failure.fail("service Close") },
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Start(ctx) }()

	_, method, _ := strings.Cut(hook, " ")
	switch method {
	case "Register", "Init", "Prepare":
		// Startup fails without help.
	case "Run":
		waitForAppState(t, app, appStateRunning)
		close(failure.trigger)
	default:
		waitForAppState(t, app, appStateRunning)
		cancel()
	}

	select {
	case err := <-done:
		return hookScenario{events: events.snapshot(), err: err, logs: logger.snapshot()}
	case <-time.After(5 * time.Second):
		t.Fatalf("Start did not return after %s failed", hook)
		return hookScenario{}
	}
}

func TestHookPanicsAreHandledLikeErrors(t *testing.T) {
	hooks := []string{
		"module Register", "module Init", "module Run", "module Stop", "module Close",
		"service Run", "service Stop", "service Close",
		"finalizer Finalize", "finalizer Close",
		"transport Prepare", "transport Run", "transport Stop",
	}
	for _, hook := range hooks {
		t.Run(hook, func(t *testing.T) {
			failed := runHookScenario(t, hook, false)
			panicked := runHookScenario(t, hook, true)

			if !errors.Is(failed.err, errHookFailed) {
				t.Fatalf("returned error: Start() = %v, want %v", failed.err, errHookFailed)
			}
			var panicErr *PanicError
			if !errors.As(panicked.err, &panicErr) || panicErr.Value != "boom" || len(panicErr.Stack) == 0 {
				t.Fatalf("panic: Start() = %v, want a *PanicError with value boom and a stack", panicked.err)
			}
			if got := strings.ReplaceAll(panicked.err.Error(), "panic: boom", errHookFailed.Error()); got != failed.err.Error() {
				t.Fatalf("panic: Start() = %q, want the same error as a returned error: %q", panicked.err, failed.err)
			}
			if !slices.Equal(panicked.events, failed.events) {
				t.Fatalf("panic events = %v\nwant the same as a returned error: %v", panicked.events, failed.events)
			}
			assertRecoveredPanicLogged(t, panicked.logs, hook, 1)
			assertRecoveredPanicLogged(t, failed.logs, hook, 0)
		})
	}
}

func TestRunnerPanicClosesOtherComponents(t *testing.T) {
	result := runHookScenario(t, "module Run", true)
	if errors.Is(result.err, ErrShutdownIncomplete) {
		t.Fatalf("Start() = %v, want a completed shutdown", result.err)
	}
	for _, event := range []string{
		"stop transport edge",
		"close module victim",
		"close module sibling",
		"close service database",
		"close service cache",
		"finalize service telemetry",
		"close service telemetry",
	} {
		if !slices.Contains(result.events, event) {
			t.Errorf("events = %v, missing %q", result.events, event)
		}
	}
}

func TestPanicErrorUnwrapsErrorValues(t *testing.T) {
	cause := errors.New("cause")
	if err := error(&PanicError{Value: cause}); !errors.Is(err, cause) {
		t.Fatalf("errors.Is(%v, cause) = false", err)
	}
	if err := (&PanicError{Value: "text"}).Unwrap(); err != nil {
		t.Fatalf("Unwrap() = %v, want nil for a non-error value", err)
	}
}

func assertRecoveredPanicLogged(t *testing.T, logs []logEntry, hook string, want int) {
	t.Helper()
	kind, method, _ := strings.Cut(hook, " ")
	if kind == "finalizer" {
		kind = "service"
	}
	var found int
	for _, entry := range logs {
		if entry.msg != "recovered panic" {
			continue
		}
		found++
		if entry.level != "error" || entry.attrs["hook"] != method || entry.attrs[kind] == nil ||
			!strings.Contains(fmt.Sprint(entry.attrs["stack"]), "panic_test.go") {
			t.Fatalf("recovered panic log = %+v, want level error, hook %s, a %s key and a stack", entry, method, kind)
		}
	}
	if found != want {
		t.Fatalf("recovered panic logged %d times, want %d", found, want)
	}
}
