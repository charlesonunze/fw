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
// errHookFailed or by panicking. A nil *hookFailure never fails.
type hookFailure struct {
	hook  string
	panic bool
	// trigger makes a failing Run hook fail once the app is running.
	trigger chan struct{}
}

func (f *hookFailure) fail(hook string) error {
	if f == nil || f.hook != hook {
		return nil
	}
	if f.panic {
		panic("boom")
	}
	return errHookFailed
}

func (f *hookFailure) run(ctx context.Context, hook string) error {
	if f != nil && f.hook == hook {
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

type hookModule struct {
	name    string
	events  *eventRecorder
	failure *hookFailure
}

func (m *hookModule) Name() ModuleName              { return ModuleName(m.name) }
func (*hookModule) Imports() []ModuleName           { return nil }
func (*hookModule) Health(context.Context) error    { return nil }
func (m *hookModule) Run(ctx context.Context) error { return m.failure.run(ctx, "module Run") }

func (m *hookModule) Register(*Deps) error {
	m.events.add("register module " + m.name)
	return m.failure.fail("module Register")
}

func (m *hookModule) Init(context.Context, *Deps) error {
	m.events.add("init module " + m.name)
	return m.failure.fail("module Init")
}

func (m *hookModule) Stop(context.Context) error {
	m.events.add("stop module " + m.name)
	return m.failure.fail("module Stop")
}

func (m *hookModule) Close() error {
	m.events.add("close module " + m.name)
	return m.failure.fail("module Close")
}

type hookService struct {
	name    string
	events  *eventRecorder
	failure *hookFailure
}

func (s *hookService) Name() string                  { return s.name }
func (*hookService) Health(context.Context) error    { return nil }
func (s *hookService) Run(ctx context.Context) error { return s.failure.run(ctx, "service Run") }

func (s *hookService) Stop(context.Context) error {
	s.events.add("stop service " + s.name)
	return s.failure.fail("service Stop")
}

func (s *hookService) Close() error {
	s.events.add("close service " + s.name)
	return s.failure.fail("service Close")
}

type hookFinalizer struct {
	name    string
	events  *eventRecorder
	failure *hookFailure
}

func (s *hookFinalizer) Name() string               { return s.name }
func (*hookFinalizer) Health(context.Context) error { return nil }

func (s *hookFinalizer) Finalize(context.Context) error {
	s.events.add("finalize service " + s.name)
	return s.failure.fail("finalizer Finalize")
}

func (s *hookFinalizer) Close() error {
	s.events.add("close service " + s.name)
	return s.failure.fail("finalizer Close")
}

type hookTransport struct {
	events  *eventRecorder
	failure *hookFailure
}

func (*hookTransport) Name() string                    { return "edge" }
func (t *hookTransport) Run(ctx context.Context) error { return t.failure.run(ctx, "transport Run") }

func (t *hookTransport) Prepare(context.Context, TransportDeps) error {
	t.events.add("prepare transport")
	return t.failure.fail("transport Prepare")
}

func (t *hookTransport) Stop(context.Context) error {
	t.events.add("stop transport")
	return t.failure.fail("transport Stop")
}

type hookScenario struct {
	events []string
	err    error
	logs   []healthLogEntry
}

// runHookScenario starts an app with a module, application services, a
// finalizer and a transport, makes hook fail, and returns what happened.
func runHookScenario(t *testing.T, hook string, panics bool) hookScenario {
	t.Helper()
	events := &eventRecorder{}
	failure := &hookFailure{hook: hook, panic: panics, trigger: make(chan struct{})}
	logger := &healthTestLogger{}
	app := New(Config{
		Logger:     slog.New(logger),
		Transports: []Transport{&hookTransport{events: events, failure: failure}},
	})
	app.RegisterModules(
		&hookModule{name: "sibling", events: events},
		&hookModule{name: "victim", events: events, failure: failure},
	)
	for _, service := range []Service{
		&hookFinalizer{name: "telemetry", events: events, failure: failure},
		&hookService{name: "cache", events: events},
		&hookService{name: "database", events: events, failure: failure},
	} {
		if err := app.RegisterService(service); err != nil {
			t.Fatal(err)
		}
	}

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
		"stop transport",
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

func assertRecoveredPanicLogged(t *testing.T, logs []healthLogEntry, hook string, want int) {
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
		attrs := logAttrs(entry.args)
		if entry.level != "error" || attrs["hook"] != method || attrs[kind] == nil ||
			!strings.Contains(fmt.Sprint(attrs["stack"]), "panic_test.go") {
			t.Fatalf("recovered panic log = %+v, want level error, hook %s, a %s key and a stack", entry, method, kind)
		}
	}
	if found != want {
		t.Fatalf("recovered panic logged %d times, want %d", found, want)
	}
}

func logAttrs(args []any) map[string]any {
	attrs := make(map[string]any, len(args)/2)
	for i := 0; i+1 < len(args); i += 2 {
		if key, ok := args[i].(string); ok {
			attrs[key] = args[i+1]
		}
	}
	return attrs
}
