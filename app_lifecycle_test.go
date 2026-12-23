package fw

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// discardLogger returns a logger that drops everything.
func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestStartClosesResourcesAfterModuleInitFailure(t *testing.T) {
	recorder := &eventRecorder{}
	initialized := &fakeModule{name: "todo", recorder: recorder}
	failing := &fakeModule{
		name: "auth", imports: []ModuleName{"todo"}, recorder: recorder,
		init: func(context.Context, *Deps) error { return errors.New("broken wiring") },
	}
	pending := &fakeModule{name: "user", imports: []ModuleName{"auth"}, recorder: recorder}

	logger := &logRecorder{}
	app := New(Config{Logger: slog.New(logger)})
	registerService(t, app, plainService{&fakeService{name: "postgres", recorder: recorder}})
	registerService(t, app, plainService{&fakeService{name: "rabbitmq", recorder: recorder}})
	app.RegisterModules(plainModule{initialized}, plainModule{failing}, plainModule{pending})

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), `fw: initialize module "auth": broken wiring`) {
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
	if events := recorder.snapshot(); !slices.Equal(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
	assertNoErrorLogs(t, logger)
}

func TestStartClosesResourcesAfterModuleRegistrationFailure(t *testing.T) {
	recorder := &eventRecorder{}
	registered := &fakeModule{name: "todo", recorder: recorder}
	failing := &fakeModule{
		name: "auth", imports: []ModuleName{"todo"}, recorder: recorder,
		register: func(*Deps) error { return errors.New("duplicate service") },
	}
	skipped := &fakeModule{name: "user", imports: []ModuleName{"auth"}, recorder: recorder}

	app := New(Config{Logger: discardLogger()})
	registerService(t, app, plainService{&fakeService{name: "postgres", recorder: recorder}})
	app.RegisterModules(plainModule{registered}, plainModule{failing}, plainModule{skipped})

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), `fw: register module "auth": duplicate service`) {
		t.Fatalf("Start() error = %v, want auth registration error", err)
	}

	want := []string{
		"register module todo",
		"register module auth",
		"close module auth",
		"close module todo",
		"close service postgres",
	}
	if events := recorder.snapshot(); !slices.Equal(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
}

func TestStartClosesPreRegisteredServicesAfterSetupFailure(t *testing.T) {
	recorder := &eventRecorder{}
	var transport *fakeTransport
	app := New(Config{
		Logger:     discardLogger(),
		Transports: []Transport{transport},
	})
	registerService(t, app, plainService{&fakeService{name: "postgres", recorder: recorder}})

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "transport 0 is nil") {
		t.Fatalf("Start() error = %v, want nil transport error", err)
	}
	want := []string{"close service postgres"}
	if events := recorder.snapshot(); !slices.Equal(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
}

func TestStartClosesResourcesAfterTransportPreparationFailure(t *testing.T) {
	recorder := &eventRecorder{}
	prepareErr := errors.New("address already in use")
	app := New(Config{
		Logger: discardLogger(),
		Transports: []Transport{&fakeTransport{
			name:    "http",
			prepare: func(context.Context, TransportDeps) error { return prepareErr },
		}},
	})
	registerService(t, app, plainService{&fakeService{name: "postgres", recorder: recorder}})
	app.RegisterModules(plainModule{&fakeModule{name: "user", recorder: recorder}})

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
	if events := recorder.snapshot(); !slices.Equal(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}
}

func TestStartStopsOnlySuccessfullyPreparedTransports(t *testing.T) {
	recorder := &eventRecorder{}
	prepareErr := errors.New("address already in use")
	first := &fakeTransport{name: "http", recorder: recorder}
	second := &fakeTransport{
		name: "grpc", recorder: recorder,
		prepare: func(context.Context, TransportDeps) error { return prepareErr },
	}
	app := New(Config{
		Logger:     discardLogger(),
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
	if events := recorder.snapshot(); !slices.Equal(events, want) {
		t.Fatalf("transport events = %v, want %v", events, want)
	}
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
	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(&fakeModule{name: "todo", recorder: events})
	stop := startRunningApp(t, app)

	late := &fakeService{name: "late", recorder: events}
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

func TestRegisterModulesAfterStartFails(t *testing.T) {
	app := New(Config{Logger: discardLogger()})
	stop := startRunningApp(t, app)
	defer func() {
		if err := stop(); err != nil {
			t.Errorf("Start() error = %v", err)
		}
	}()

	err := app.RegisterModules(&fakeModule{name: "late"})
	if err == nil || !strings.Contains(err.Error(), "register modules before Start") {
		t.Fatalf("RegisterModules() after Start error = %v, want one naming the misuse", err)
	}
	if report := app.evaluateHealth(t.Context()); len(report.Modules) != 0 {
		t.Fatalf("readiness modules = %v, want the rejected module left out", report.Modules)
	}
}

// Late registration used to race with readiness evaluation (audit probe C).
func TestLateRegistrationDoesNotRaceWithReadiness(t *testing.T) {
	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(&fakeModule{name: "todo"})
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
				_ = app.RegisterService(&fakeService{name: name})
				_ = app.RegisterModules(&fakeModule{name: name})
			}
		})
	}
	wg.Wait()
	if err := stop(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
}

func TestRegistrationBeforeStartIsSafeForConcurrentUse(t *testing.T) {
	app := New(Config{Logger: discardLogger()})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			name := fmt.Sprintf("component-%d", i)
			if err := app.RegisterService(&fakeService{name: name}); err != nil {
				t.Errorf("RegisterService(%s) error = %v", name, err)
			}
			if err := app.RegisterModules(&fakeModule{name: name}); err != nil {
				t.Errorf("RegisterModules(%s) error = %v", name, err)
			}
		})
	}
	wg.Wait()
	report := app.evaluateHealth(t.Context())
	if len(report.Modules) != 8 || len(report.Services) != 8 {
		t.Fatalf("readiness = %d modules and %d services, want 8 of each", len(report.Modules), len(report.Services))
	}
}
