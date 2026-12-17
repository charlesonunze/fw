package fw

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type lifecycleService struct {
	name   string
	events *[]string
}

func (s *lifecycleService) Name() string               { return s.name }
func (*lifecycleService) Health(context.Context) error { return nil }

func (s *lifecycleService) Close() error {
	*s.events = append(*s.events, "close service "+s.name)
	return nil
}

type lifecycleModule struct {
	name        string
	imports     []ModuleName
	registerErr error
	initErr     error
	events      *[]string
}

func (m *lifecycleModule) Name() ModuleName      { return ModuleName(m.name) }
func (m *lifecycleModule) Imports() []ModuleName { return m.imports }

func (m *lifecycleModule) Register(*Deps) error {
	*m.events = append(*m.events, "register module "+m.name)
	return m.registerErr
}

func (m *lifecycleModule) Init(context.Context, *Deps) error {
	*m.events = append(*m.events, "init module "+m.name)
	return m.initErr
}

func (*lifecycleModule) Health(context.Context) error { return nil }

func (m *lifecycleModule) Close() error {
	*m.events = append(*m.events, "close module "+m.name)
	return nil
}

type discardLogger struct{}

func (discardLogger) Info(string, ...any)  {}
func (discardLogger) Error(string, ...any) {}
func (discardLogger) Debug(string, ...any) {}
func (discardLogger) Warn(string, ...any)  {}
func (l discardLogger) With(...any) Logger { return l }

func TestStartClosesResourcesAfterModuleInitFailure(t *testing.T) {
	var events []string
	initialized := &lifecycleModule{name: "todo", events: &events}
	failing := &lifecycleModule{
		name: "auth", imports: []ModuleName{"todo"},
		initErr: errors.New("broken wiring"), events: &events,
	}
	pending := &lifecycleModule{name: "user", imports: []ModuleName{"auth"}, events: &events}

	logger := &healthTestLogger{}
	app := New(Config{Logger: logger})
	if err := app.RegisterService(&lifecycleService{name: "postgres", events: &events}); err != nil {
		t.Fatalf("RegisterService(postgres) error = %v", err)
	}
	if err := app.RegisterService(&lifecycleService{name: "rabbitmq", events: &events}); err != nil {
		t.Fatalf("RegisterService(rabbitmq) error = %v", err)
	}
	app.RegisterModules(initialized, failing, pending)

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), `failed to initialize module "auth"`) {
		t.Fatalf("Start() error = %v, want auth initialization error", err)
	}
	want := []string{
		"register module todo",
		"register module auth",
		"register module user",
		"init module todo",
		"init module auth",
		"close module user",
		"close module auth",
		"close module todo",
		"close service rabbitmq",
		"close service postgres",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
	assertNoErrorLogs(t, logger)
}

func TestStartClosesResourcesAfterModuleRegistrationFailure(t *testing.T) {
	var events []string
	registered := &lifecycleModule{name: "todo", events: &events}
	failing := &lifecycleModule{
		name: "auth", imports: []ModuleName{"todo"},
		registerErr: errors.New("duplicate service"), events: &events,
	}
	skipped := &lifecycleModule{name: "user", imports: []ModuleName{"auth"}, events: &events}

	app := New(Config{Logger: discardLogger{}})
	if err := app.RegisterService(&lifecycleService{name: "postgres", events: &events}); err != nil {
		t.Fatalf("RegisterService() error = %v", err)
	}
	app.RegisterModules(registered, failing, skipped)

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), `failed to register module "auth"`) {
		t.Fatalf("Start() error = %v, want auth registration error", err)
	}

	want := []string{
		"register module todo",
		"register module auth",
		"close module auth",
		"close module todo",
		"close service postgres",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
}

func TestStartClosesPreRegisteredServicesAfterSetupFailure(t *testing.T) {
	var events []string
	var transport *lifecycleTransport
	app := New(Config{
		Logger:     discardLogger{},
		Transports: []Transport{transport},
	})
	if err := app.RegisterService(&lifecycleService{name: "postgres", events: &events}); err != nil {
		t.Fatalf("RegisterService() error = %v", err)
	}

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "transport 0 is nil") {
		t.Fatalf("Start() error = %v, want nil transport error", err)
	}
	want := []string{"close service postgres"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
}

func TestStartClosesResourcesAfterTransportPreparationFailure(t *testing.T) {
	var events []string
	service := &lifecycleService{name: "postgres", events: &events}
	module := &lifecycleModule{name: "user", events: &events}
	prepareErr := errors.New("address already in use")
	app := New(Config{
		Logger:     discardLogger{},
		Transports: []Transport{&lifecycleTransport{prepareErr: prepareErr}},
	})
	if err := app.RegisterService(service); err != nil {
		t.Fatalf("RegisterService() error = %v", err)
	}
	app.RegisterModules(module)

	err := app.Start(context.Background())
	if !errors.Is(err, prepareErr) {
		t.Fatalf("Start() error = %v, want transport preparation error", err)
	}
	want := []string{
		"register module user",
		"init module user",
		"close module user",
		"close service postgres",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
}

func TestStartStopsOnlySuccessfullyPreparedTransports(t *testing.T) {
	var events []string
	prepareErr := errors.New("address already in use")
	first := &recordingTransport{name: "http", events: &events}
	second := &recordingTransport{name: "grpc", events: &events, prepareErr: prepareErr}
	app := New(Config{
		Logger:     discardLogger{},
		Transports: []Transport{first, second},
	})

	err := app.Start(context.Background())
	if !errors.Is(err, prepareErr) {
		t.Fatalf("Start() error = %v, want transport preparation error", err)
	}
	want := []string{
		"prepare transport http",
		"prepare transport grpc",
		"stop transport http",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("transport events = %v, want %v", events, want)
	}
}

type lifecycleTransport struct {
	prepareErr error
}

func (*lifecycleTransport) Name() string { return "test" }

func (t *lifecycleTransport) Prepare(context.Context, TransportDeps) error {
	return t.prepareErr
}

func (*lifecycleTransport) Run(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func (*lifecycleTransport) Stop(context.Context) error { return nil }

type recordingTransport struct {
	name       string
	events     *[]string
	prepareErr error
}

func (t *recordingTransport) Name() string { return t.name }

func (t *recordingTransport) Prepare(context.Context, TransportDeps) error {
	*t.events = append(*t.events, "prepare transport "+t.name)
	return t.prepareErr
}

func (*recordingTransport) Run(context.Context) error { return nil }

func (t *recordingTransport) Stop(context.Context) error {
	*t.events = append(*t.events, "stop transport "+t.name)
	return nil
}

// startRunningApp starts app and waits until it is running. The returned stop
// function cancels the app and returns Start's result.
func startRunningApp(t *testing.T, app *App) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.Start(ctx) }()
	waitForAppState(t, app, appStateRunning)
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Start did not return after cancellation")
			return nil
		}
	}
}

func TestRegisterServiceAfterStartFails(t *testing.T) {
	events := &eventRecorder{}
	app := New(Config{Logger: discardLogger{}})
	app.RegisterModules(&hookModule{name: "todo", events: events})
	stop := startRunningApp(t, app)

	late := &hookService{name: "late", events: events}
	if err := app.RegisterService(late); err == nil || !strings.Contains(err.Error(), "register services before Start") {
		t.Fatalf("RegisterService() after Start error = %v, want a rejection", err)
	}
	if report := app.evaluateHealth(t.Context()); len(report.Services) != 0 {
		t.Fatalf("readiness services = %v, want the rejected service left out", report.Services)
	}
	if err := stop(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if slices.Contains(events.snapshot(), "close service late") {
		t.Fatal("rejected service was closed")
	}
	if err := app.RegisterService(late); err == nil {
		t.Fatal("RegisterService() after shutdown error = nil, want a rejection")
	}
}

func TestRegisterModulesAfterStartPanics(t *testing.T) {
	app := New(Config{Logger: discardLogger{}})
	stop := startRunningApp(t, app)
	defer func() {
		if err := stop(); err != nil {
			t.Errorf("Start() error = %v", err)
		}
	}()

	recovered := func() (value any) {
		defer func() { value = recover() }()
		app.RegisterModules(&hookModule{name: "late", events: &eventRecorder{}})
		return nil
	}()
	if message, _ := recovered.(string); !strings.Contains(message, "RegisterModules called after Start") {
		t.Fatalf("RegisterModules() after Start recovered %v, want a panic naming the misuse", recovered)
	}
	if report := app.evaluateHealth(t.Context()); len(report.Modules) != 0 {
		t.Fatalf("readiness modules = %v, want the rejected module left out", report.Modules)
	}
}

// Late registration used to race with readiness evaluation (audit probe C).
func TestLateRegistrationDoesNotRaceWithReadiness(t *testing.T) {
	app := New(Config{Logger: discardLogger{}})
	app.RegisterModules(&hookModule{name: "todo", events: &eventRecorder{}})
	stop := startRunningApp(t, app)

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 20 {
				app.evaluateHealth(t.Context())
			}
		})
		wg.Go(func() {
			name := fmt.Sprintf("late-%d", i)
			for range 20 {
				_ = app.RegisterService(&hookService{name: name, events: &eventRecorder{}})
				func() {
					defer func() { _ = recover() }()
					app.RegisterModules(&hookModule{name: name, events: &eventRecorder{}})
				}()
			}
		})
	}
	wg.Wait()
	if err := stop(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
}

func TestRegistrationBeforeStartIsSafeForConcurrentUse(t *testing.T) {
	app := New(Config{Logger: discardLogger{}})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			name := fmt.Sprintf("component-%d", i)
			if err := app.RegisterService(&hookService{name: name, events: &eventRecorder{}}); err != nil {
				t.Errorf("RegisterService(%s) error = %v", name, err)
			}
			app.RegisterModules(&hookModule{name: name, events: &eventRecorder{}})
		})
	}
	wg.Wait()
	report := app.evaluateHealth(t.Context())
	if len(report.Modules) != 8 || len(report.Services) != 8 {
		t.Fatalf("readiness = %d modules and %d services, want 8 of each", len(report.Modules), len(report.Services))
	}
}
