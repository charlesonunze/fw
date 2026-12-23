package fw

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
)

// Each fake records the hooks that fw calls on it, such as "stop module user",
// and then does what the test set for that hook. By default Run waits until its
// context ends, and the other hooks succeed. Health and Run aren't recorded,
// because fw calls them at the same time as other hooks.

// fakeModule is a Module, a Runner and a Stopper. It's only a Module inside a
// plainModule.
type fakeModule struct {
	name     string
	imports  []ModuleName
	recorder *eventRecorder
	register func(*Deps) error
	init     func(context.Context, *Deps) error
	health   func(context.Context) error
	run      func(context.Context) error
	stop     func(context.Context) error
	close    func() error
}

type plainModule struct{ Module }

func (m *fakeModule) Name() ModuleName                 { return ModuleName(m.name) }
func (m *fakeModule) Imports() []ModuleName            { return m.imports }
func (m *fakeModule) Health(ctx context.Context) error { return callHook(ctx, m.health) }
func (m *fakeModule) Run(ctx context.Context) error    { return callRun(ctx, m.run) }

func (m *fakeModule) Register(deps *Deps) error {
	m.recorder.add("register module " + m.name)
	if m.register == nil {
		return nil
	}
	return m.register(deps)
}

func (m *fakeModule) Init(ctx context.Context, deps *Deps) error {
	m.recorder.add("init module " + m.name)
	if m.init == nil {
		return nil
	}
	return m.init(ctx, deps)
}

func (m *fakeModule) Stop(ctx context.Context) error {
	m.recorder.add("stop module " + m.name)
	return callHook(ctx, m.stop)
}

func (m *fakeModule) Close() error {
	m.recorder.add("close module " + m.name)
	return callClose(m.close)
}

// fakeService is a Service, a Runner and a Stopper. It's only a Service inside
// a plainService.
type fakeService struct {
	name     string
	recorder *eventRecorder
	health   func(context.Context) error
	run      func(context.Context) error
	stop     func(context.Context) error
	close    func() error
}

type plainService struct{ Service }

func (s *fakeService) Name() string                     { return s.name }
func (s *fakeService) Health(ctx context.Context) error { return callHook(ctx, s.health) }
func (s *fakeService) Run(ctx context.Context) error    { return callRun(ctx, s.run) }

func (s *fakeService) Stop(ctx context.Context) error {
	s.recorder.add("stop service " + s.name)
	return callHook(ctx, s.stop)
}

func (s *fakeService) Close() error {
	s.recorder.add("close service " + s.name)
	return callClose(s.close)
}

// fakeFinalizer is a fakeService that is also a Finalizer.
type fakeFinalizer struct {
	fakeService
	finalize func(context.Context) error
}

func (f *fakeFinalizer) Finalize(ctx context.Context) error {
	f.recorder.add("finalize service " + f.name)
	return callHook(ctx, f.finalize)
}

type fakeTransport struct {
	name     string
	recorder *eventRecorder
	prepare  func(context.Context, TransportDeps) error
	run      func(context.Context) error
	stop     func(context.Context) error
}

func (t *fakeTransport) Name() string                  { return t.name }
func (t *fakeTransport) Run(ctx context.Context) error { return callRun(ctx, t.run) }

func (t *fakeTransport) Prepare(ctx context.Context, deps TransportDeps) error {
	t.recorder.add("prepare transport " + t.name)
	if t.prepare == nil {
		return nil
	}
	return t.prepare(ctx, deps)
}

func (t *fakeTransport) Stop(ctx context.Context) error {
	t.recorder.add("stop transport " + t.name)
	return callHook(ctx, t.stop)
}

func callHook(ctx context.Context, hook func(context.Context) error) error {
	if hook == nil {
		return nil
	}
	return hook(ctx)
}

func callRun(ctx context.Context, run func(context.Context) error) error {
	if run == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	return run(ctx)
}

func callClose(hook func() error) error {
	if hook == nil {
		return nil
	}
	return hook()
}

// signalRun returns a Run that closes started and waits until its context ends.
func signalRun(started chan<- struct{}) func(context.Context) error {
	return func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
}

// eventRecorder keeps events in order. A nil one drops them.
type eventRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *eventRecorder) add(event string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *eventRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

type logEntry struct {
	level string
	msg   string
	attrs map[string]any
}

// logRecorder is a slog.Handler that keeps every entry, without the attributes
// added through With: the tests look only at each call's own. It also adds each
// one to recorder, as "log shutdown complete" or "log state closed".
type logRecorder struct {
	recorder *eventRecorder
	mu       sync.Mutex
	entries  []logEntry
}

func (*logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler     { return l }
func (l *logRecorder) WithGroup(string) slog.Handler          { return l }

func (l *logRecorder) Handle(_ context.Context, record slog.Record) error {
	entry := logEntry{
		level: strings.ToLower(record.Level.String()),
		msg:   record.Message,
		attrs: make(map[string]any),
	}
	record.Attrs(func(attr slog.Attr) bool {
		entry.attrs[attr.Key] = attr.Value.Any()
		return true
	})
	event := "log " + entry.msg
	if entry.msg == "application state changed" {
		event = fmt.Sprintf("log state %v", entry.attrs["to"])
	}
	l.recorder.add(event)

	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
	return nil
}

func (l *logRecorder) snapshot() []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.entries)
}
