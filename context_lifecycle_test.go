package fw

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestStartAndStopCoordinateComponentLifecycle(t *testing.T) {
	recorder := &eventRecorder{}
	moduleStarted := make(chan struct{})
	serviceStarted := make(chan struct{})
	module := &fakeModule{name: "todo", recorder: recorder, run: func(ctx context.Context) error {
		defer recorder.add("runner stopped module todo")
		return signalRun(moduleStarted)(ctx)
	}}
	service := &fakeService{name: "postgres", recorder: recorder, run: func(ctx context.Context) error {
		defer recorder.add("runner stopped service postgres")
		return signalRun(serviceStarted)(ctx)
	}}
	app := New(Config{Logger: discardLogger()})
	registerService(t, app, service)
	app.RegisterModules(module)

	startDone := make(chan error, 1)
	go func() { startDone <- app.Start(context.Background()) }()
	waitForSignal(t, moduleStarted, "module runner")
	waitForSignal(t, serviceStarted, "service runner")

	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := app.Stop(context.Background()); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}

	events := recorder.snapshot()
	assertBefore(t, events, "stop module todo", "stop service postgres")
	assertBefore(t, events, "runner stopped module todo", "stop service postgres")
	assertBefore(t, events, "stop service postgres", "close module todo")
	assertBefore(t, events, "runner stopped service postgres", "close module todo")
	assertBefore(t, events, "close module todo", "close service postgres")
}

func TestRunnerFailureStopsApplicationAndPropagates(t *testing.T) {
	runErr := errors.New("consumer disconnected")
	recorder := &eventRecorder{}
	app := New(Config{Logger: discardLogger()})
	registerService(t, app, &fakeService{name: "rabbitmq", recorder: recorder})
	app.RegisterModules(&fakeModule{
		name: "notification", recorder: recorder,
		run: func(context.Context) error { return runErr },
	})

	err := app.Start(context.Background())
	if !errors.Is(err, runErr) {
		t.Fatalf("Start() error = %v, want runner error", err)
	}
	if stopErr := app.Stop(context.Background()); !errors.Is(stopErr, runErr) {
		t.Fatalf("Stop() after failure error = %v, want runner error", stopErr)
	}

	events := recorder.snapshot()
	assertContains(t, events, "stop module notification")
	assertContains(t, events, "stop service rabbitmq")
	assertBefore(t, events, "close module notification", "close service rabbitmq")
}

func TestRunnerThatEndsEarlyStopsApplication(t *testing.T) {
	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(&fakeModule{name: "notification", run: func(context.Context) error { return nil }})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	err := app.Start(ctx)
	if err == nil || !strings.Contains(err.Error(), `module runner "notification": stopped unexpectedly`) {
		t.Fatalf("Start() error = %v, want one about the runner that ended", err)
	}
}

func TestRunnerErrorWhileStoppingIsReported(t *testing.T) {
	flushErr := errors.New("flush failed")
	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(&fakeModule{name: "notification", run: func(ctx context.Context) error {
		<-ctx.Done()
		return flushErr
	}})
	stop := startRunningApp(t, app)
	if err := stop(); !errors.Is(err, flushErr) {
		t.Fatalf("Start() error = %v, want %v", err, flushErr)
	}
}

func TestStopDuringStartupCancelsModuleInit(t *testing.T) {
	recorder := &eventRecorder{}
	initStarted := make(chan struct{})
	module := &fakeModule{name: "todo", recorder: recorder, init: func(ctx context.Context, _ *Deps) error {
		close(initStarted)
		<-ctx.Done()
		recorder.add("init cancelled module todo")
		return ctx.Err()
	}}
	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(module)

	startDone := make(chan error, 1)
	go func() { startDone <- app.Start(context.Background()) }()
	waitForSignal(t, initStarted, "module initialization")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.Stop(ctx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() error = %v, want graceful startup cancellation", err)
	}

	events := recorder.snapshot()
	assertBefore(t, events, "init cancelled module todo", "stop module todo")
	assertBefore(t, events, "stop module todo", "close module todo")
}

// A hook that ignores a shutdown still finishes, but the next step of startup
// doesn't begin.
func TestShutdownDuringAHookSkipsTheNextStep(t *testing.T) {
	for hook, want := range map[string][]string{
		"register": {"register module user", "close module user"},
		"init":     {"register module user", "init module user", "stop module user", "close module user"},
		"prepare": {
			"register module user", "init module user", "prepare transport http",
			"stop transport http", "stop module user", "close module user",
		},
	} {
		t.Run(hook, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			recorder := &eventRecorder{}
			run := func(context.Context) error { t.Error("Run was called"); return nil }
			module := &fakeModule{name: "user", recorder: recorder, run: run}
			transport := &fakeTransport{name: "http", recorder: recorder, run: run}
			switch hook {
			case "register":
				module.register = func(*Deps) error { cancel(); return nil }
			case "init":
				module.init = func(context.Context, *Deps) error { cancel(); return nil }
			case "prepare":
				transport.prepare = func(context.Context, TransportDeps) error { cancel(); return nil }
			}
			app := New(Config{Logger: discardLogger(), Transports: []Transport{transport}})
			app.RegisterModules(module)

			if err := app.Start(ctx); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			if events := recorder.snapshot(); !slices.Equal(events, want) {
				t.Fatalf("events = %v, want %v", events, want)
			}
		})
	}
}

func TestTransportPreparationFailureDoesNotStartRunners(t *testing.T) {
	var runnerStarted atomic.Bool
	prepareErr := errors.New("address already in use")
	app := New(Config{
		Logger: discardLogger(),
		Transports: []Transport{&fakeTransport{
			name:    "http",
			prepare: func(context.Context, TransportDeps) error { return prepareErr },
		}},
	})
	app.RegisterModules(&fakeModule{name: "todo", run: func(context.Context) error {
		runnerStarted.Store(true)
		return nil
	}})

	err := app.Start(context.Background())
	if !errors.Is(err, prepareErr) {
		t.Fatalf("Start() error = %v, want transport preparation error", err)
	}
	if runnerStarted.Load() {
		t.Fatal("module runner started before transports were prepared")
	}
}

func TestContextCancellationGracefullyStopsTransports(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	recorder := &eventRecorder{}
	httpRun := make(chan struct{})
	grpcRun := make(chan struct{})
	app := New(Config{
		Logger: discardLogger(),
		Transports: []Transport{
			&fakeTransport{name: "http", recorder: recorder, run: signalRun(httpRun)},
			&fakeTransport{name: "grpc", recorder: recorder, run: signalRun(grpcRun)},
		},
	})

	done := make(chan error, 1)
	go func() { done <- app.Start(ctx) }()
	waitForSignal(t, httpRun, "HTTP transport")
	waitForSignal(t, grpcRun, "gRPC transport")
	waitForAppState(t, app, appStateRunning)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Start() error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("transports did not stop after context cancellation")
	}
	assertContains(t, recorder.snapshot(), "stop transport http")
	assertContains(t, recorder.snapshot(), "stop transport grpc")
}

func TestTransportFailureStopsApplicationAndPropagates(t *testing.T) {
	runErr := errors.New("listener failed")
	recorder := &eventRecorder{}
	app := New(Config{
		Logger: discardLogger(),
		Transports: []Transport{&fakeTransport{
			name: "http", recorder: recorder,
			run: func(context.Context) error { return runErr },
		}},
	})

	err := app.Start(context.Background())
	if !errors.Is(err, runErr) {
		t.Fatalf("Start() error = %v, want transport failure", err)
	}
	assertContains(t, recorder.snapshot(), "stop transport http")
}

func TestReadinessIsUnavailableWhileStopping(t *testing.T) {
	stopStarted := make(chan struct{})
	releaseStop := make(chan struct{})
	module := &fakeModule{name: "todo", stop: func(context.Context) error {
		close(stopStarted)
		<-releaseStop
		return nil
	}}
	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(module)

	startDone := make(chan error, 1)
	go func() { startDone <- app.Start(context.Background()) }()
	waitForAppState(t, app, appStateRunning)

	stopDone := make(chan error, 1)
	go func() { stopDone <- app.Stop(context.Background()) }()
	waitForSignal(t, stopStarted, "module stop")
	if app.evaluateHealth(context.Background()).Healthy {
		t.Fatal("application remained ready while stopping")
	}
	close(releaseStop)
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() error = %v", err)
	}
}

func TestLifecycleAggregatesRunnerAndCloseErrors(t *testing.T) {
	runErr := errors.New("runner failed")
	moduleCloseErr := errors.New("module close failed")
	serviceCloseErr := errors.New("service close failed")
	logger := &logRecorder{}
	app := New(Config{Logger: slog.New(logger)})
	registerService(t, app, &fakeService{name: "postgres", close: func() error { return serviceCloseErr }})
	app.RegisterModules(&fakeModule{
		name:  "todo",
		run:   func(context.Context) error { return runErr },
		close: func() error { return moduleCloseErr },
	})

	err := app.Start(context.Background())
	for _, want := range []error{runErr, moduleCloseErr, serviceCloseErr} {
		if !errors.Is(err, want) {
			t.Errorf("Start() error = %v, missing %v", err, want)
		}
	}
	if errors.Is(err, ErrShutdownIncomplete) {
		t.Fatalf("completed cleanup reported incomplete shutdown: %v", err)
	}
	for range 2 {
		if stopErr := app.Stop(t.Context()); stopErr != err {
			t.Errorf("Stop() error = %v, want the original result %v", stopErr, err)
		}
	}
	assertNoErrorLogs(t, logger)
}

func TestFinalizerRunsAfterLifecycleLogsAndBlocksStop(t *testing.T) {
	recorder := &eventRecorder{}
	finalizeStarted := make(chan struct{})
	releaseFinalize := make(chan struct{})
	app := New(Config{Logger: slog.New(&logRecorder{recorder: recorder})})
	registerService(t, app, &fakeFinalizer{
		fakeService: fakeService{name: "observability", recorder: recorder},
		finalize: func(context.Context) error {
			close(finalizeStarted)
			<-releaseFinalize
			return nil
		},
	})
	registerService(t, app, &fakeService{name: "postgres", recorder: recorder})

	startDone := make(chan error, 1)
	go func() { startDone <- app.Start(context.Background()) }()
	waitForAppState(t, app, appStateRunning)

	stopDone := make(chan error, 1)
	go func() { stopDone <- app.Stop(context.Background()) }()
	waitForSignal(t, finalizeStarted, "application service finalizer")
	waitForAppState(t, app, appStateClosed)
	select {
	case err := <-stopDone:
		t.Fatalf("Stop() returned before finalization completed: %v", err)
	default:
	}
	secondStopDone := make(chan error, 1)
	go func() { secondStopDone <- app.Stop(context.Background()) }()
	select {
	case err := <-secondStopDone:
		t.Fatalf("Stop() in closed state returned before finalization completed: %v", err)
	default:
	}
	close(releaseFinalize)

	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-secondStopDone; err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	events := recorder.snapshot()
	assertBefore(t, events, "close service postgres", "log shutdown complete")
	assertBefore(t, events, "log shutdown complete", "log state closed")
	assertBefore(t, events, "log state closed", "finalize service observability")
	assertBefore(t, events, "finalize service observability", "close service observability")
	if eventIndex(events, "stop service observability") >= 0 {
		t.Fatalf("events %v unexpectedly stop finalizer before finalization", events)
	}
}

func TestFinalizerReceivesReservedShutdownContext(t *testing.T) {
	tests := []struct {
		name                string
		shutdownTimeout     time.Duration
		finalizationTimeout time.Duration
		callerTimeout       time.Duration
		withoutFinalizer    bool
		wantWork            time.Duration
		wantReserve         time.Duration
	}{
		{name: "defaults", wantWork: 25 * time.Second, wantReserve: 5 * time.Second},
		{name: "custom", shutdownTimeout: 200 * time.Millisecond, finalizationTimeout: 80 * time.Millisecond, wantWork: 120 * time.Millisecond, wantReserve: 80 * time.Millisecond},
		{name: "short caller deadline", callerTimeout: 120 * time.Millisecond, wantWork: 60 * time.Millisecond, wantReserve: 60 * time.Millisecond},
		{name: "oversized reserve", shutdownTimeout: 200 * time.Millisecond, finalizationTimeout: time.Second, wantWork: 100 * time.Millisecond, wantReserve: 100 * time.Millisecond},
		{name: "no finalizers", shutdownTimeout: 200 * time.Millisecond, withoutFinalizer: true, wantWork: 200 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				app := New(Config{
					Logger:              discardLogger(),
					ShutdownTimeout:     tt.shutdownTimeout,
					FinalizationTimeout: tt.finalizationTimeout,
				})
				// Stopping this service takes all the time there is for it.
				registerService(t, app, &fakeService{name: "river", stop: func(ctx context.Context) error {
					<-ctx.Done()
					return nil
				}})
				finalizeErr := errors.New("not finalized")
				var budget time.Duration
				if !tt.withoutFinalizer {
					registerService(t, app, &fakeFinalizer{
						fakeService: fakeService{name: "observability"},
						finalize: func(ctx context.Context) error {
							deadline, _ := ctx.Deadline()
							finalizeErr, budget = ctx.Err(), time.Until(deadline)
							return nil
						},
					})
				}

				startDone := make(chan error, 1)
				go func() { startDone <- app.Start(t.Context()) }()
				synctest.Wait()
				ctx := t.Context()
				if tt.callerTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.callerTimeout)
					defer cancel()
				}

				startedAt := time.Now()
				if err := app.Stop(ctx); err != nil {
					t.Fatalf("Stop() error = %v", err)
				}
				if err := <-startDone; err != nil {
					t.Fatalf("Start() error = %v", err)
				}
				if elapsed := time.Since(startedAt); elapsed != tt.wantWork {
					t.Fatalf("shutdown work took %s, want %s", elapsed, tt.wantWork)
				}
				if !tt.withoutFinalizer {
					if finalizeErr != nil {
						t.Fatalf("Finalize() context error = %v, want active context", finalizeErr)
					}
					if budget != tt.wantReserve {
						t.Fatalf("Finalize() budget = %s, want %s", budget, tt.wantReserve)
					}
				}
			})
		})
	}
}

func TestFinalizationTimeoutCapsTerminalPhase(t *testing.T) {
	tests := []struct {
		name            string
		shutdownTimeout time.Duration
		callerTimeout   time.Duration
		wantDuration    time.Duration
	}{
		{name: "finalizer cap", shutdownTimeout: time.Second, wantDuration: 40 * time.Millisecond},
		{name: "short caller deadline", shutdownTimeout: time.Second, callerTimeout: 20 * time.Millisecond, wantDuration: 20 * time.Millisecond},
		{name: "short shutdown timeout", shutdownTimeout: 20 * time.Millisecond, wantDuration: 20 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				recorder := &eventRecorder{}
				ctxErrors := make(chan error, 2)
				app := New(Config{
					Logger:              discardLogger(),
					ShutdownTimeout:     tt.shutdownTimeout,
					FinalizationTimeout: 40 * time.Millisecond,
				})
				for _, name := range []string{"logs", "traces"} {
					registerService(t, app, &fakeFinalizer{
						fakeService: fakeService{name: name, recorder: recorder},
						finalize: func(ctx context.Context) error {
							ctxErrors <- ctx.Err()
							<-ctx.Done()
							return ctx.Err()
						},
					})
				}

				startDone := make(chan error, 1)
				go func() { startDone <- app.Start(t.Context()) }()
				synctest.Wait()
				ctx := t.Context()
				if tt.callerTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.callerTimeout)
					defer cancel()
				}

				startedAt := time.Now()
				if err := app.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Stop() error = %v, want finalization deadline error", err)
				}
				if err := <-startDone; !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Start() error = %v, want finalization deadline error", err)
				}
				if elapsed := time.Since(startedAt); elapsed != tt.wantDuration {
					t.Fatalf("Stop() elapsed = %s, want shared %s finalization budget", elapsed, tt.wantDuration)
				}
				if err := <-ctxErrors; err != nil {
					t.Fatalf("first Finalize() context error = %v, want nil", err)
				}
				if err := <-ctxErrors; !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("second Finalize() context error = %v, want deadline exceeded", err)
				}
				events := recorder.snapshot()
				assertContains(t, events, "close service logs")
				assertContains(t, events, "close service traces")
			})
		})
	}
}

func TestStartupStopFailureSkipsFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &eventRecorder{}
		prepareErr := errors.New("listen failed")
		app := New(Config{
			Logger: discardLogger(),
			Transports: []Transport{&fakeTransport{
				name:    "http",
				prepare: func(context.Context, TransportDeps) error { return prepareErr },
			}},
			ShutdownTimeout:     200 * time.Millisecond,
			FinalizationTimeout: 80 * time.Millisecond,
		})
		app.RegisterModules(&fakeModule{name: "todo", recorder: recorder, stop: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}})
		registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "observability", recorder: recorder}})

		startedAt := time.Now()
		err := app.Start(t.Context())
		if !errors.Is(err, prepareErr) || !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrShutdownIncomplete) {
			t.Fatalf("Start() error = %v, want preparation, stop and incomplete shutdown errors", err)
		}
		if elapsed := time.Since(startedAt); elapsed != 120*time.Millisecond {
			t.Fatalf("startup cleanup took %s, want 120ms", elapsed)
		}
		for _, event := range recorder.snapshot() {
			if strings.HasPrefix(event, "close ") || strings.HasPrefix(event, "finalize ") {
				t.Errorf("unexpected cleanup after stop failure: %s", event)
			}
		}
	})
}

func TestStopCancellationReachesFinalizer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &eventRecorder{}
		finalizeStarted := make(chan struct{})
		app := New(Config{Logger: discardLogger()})
		registerService(t, app, &fakeFinalizer{
			fakeService: fakeService{name: "observability", recorder: recorder},
			finalize: func(ctx context.Context) error {
				close(finalizeStarted)
				<-ctx.Done()
				return ctx.Err()
			},
		})
		startDone := make(chan error, 1)
		go func() { startDone <- app.Start(t.Context()) }()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stopDone := make(chan error, 1)
		go func() { stopDone <- app.Stop(ctx) }()
		<-finalizeStarted
		cancel()

		if err := <-stopDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("Stop() error = %v, want cancellation", err)
		}
		if err := <-startDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("Start() error = %v, want cancellation", err)
		}
		assertContains(t, recorder.snapshot(), "close service observability")
	})
}

func TestFinalizerErrorsAreAggregated(t *testing.T) {
	finalizeErr := errors.New("flush failed")
	closeErr := errors.New("exporter close failed")
	ctxErr := errors.New("not finalized")
	logger := &logRecorder{}
	app := New(Config{Logger: slog.New(logger)})
	registerService(t, app, &fakeFinalizer{
		fakeService: fakeService{name: "observability", close: func() error { return closeErr }},
		finalize: func(ctx context.Context) error {
			ctxErr = ctx.Err()
			return finalizeErr
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := app.Start(ctx)
	for _, want := range []error{finalizeErr, closeErr} {
		if !errors.Is(err, want) {
			t.Errorf("Start() error = %v, missing %v", err, want)
		}
	}
	if ctxErr != nil {
		t.Fatalf("Finalize() context error = %v, want fresh shutdown context after startup cancellation", ctxErr)
	}
	if stopErr := app.Stop(t.Context()); stopErr != err {
		t.Errorf("Stop() error = %v, want the original result %v", stopErr, err)
	}
	assertNoErrorLogs(t, logger)
}

func TestLifecycleLogsStateTransitions(t *testing.T) {
	logger := &logRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	app := New(Config{Logger: slog.New(logger)})

	if err := app.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	var transitions [][2]any
	for _, entry := range logger.snapshot() {
		if entry.msg == "application state changed" {
			transitions = append(transitions, [2]any{entry.attrs["from"], entry.attrs["to"]})
		}
	}
	want := [][2]any{{"new", "starting"}, {"starting", "stopping"}, {"stopping", "closed"}}
	if !slices.Equal(transitions, want) {
		t.Fatalf("state transitions = %v, want %v", transitions, want)
	}
}

func TestLifecycleRejectsInvalidCalls(t *testing.T) {
	app := New(Config{Logger: discardLogger()})
	var none context.Context
	if err := app.Start(none); err == nil || !strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("Start(nil) error = %v", err)
	}
	if err := app.Stop(none); err == nil || !strings.Contains(err.Error(), "context is nil") {
		t.Fatalf("Stop(nil) error = %v", err)
	}
	if err := app.Stop(context.Background()); err == nil || !strings.Contains(err.Error(), "has not been started") {
		t.Fatalf("Stop() before Start error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatalf("first Start() error = %v", err)
	}
	if err := app.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot start from closed state") {
		t.Fatalf("second Start() error = %v", err)
	}
	if err := app.Stop(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop() with an ended context error = %v", err)
	}
}

func waitForSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func waitForAppState(t *testing.T, app *App, want appState) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		app.lifecycleMu.Lock()
		state := app.state
		app.lifecycleMu.Unlock()
		if state == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("application did not reach %s state", want)
}

func assertNoErrorLogs(t *testing.T, logger *logRecorder) {
	t.Helper()
	for _, entry := range logger.snapshot() {
		if entry.level == "error" {
			t.Errorf("terminal error logged by fw: %s %v", entry.msg, entry.attrs)
		}
	}
}

func assertContains(t *testing.T, events []string, want string) {
	t.Helper()
	if eventIndex(events, want) < 0 {
		t.Fatalf("events %v do not contain %q", events, want)
	}
}

func assertBefore(t *testing.T, events []string, first, second string) {
	t.Helper()
	firstIndex := eventIndex(events, first)
	secondIndex := eventIndex(events, second)
	if firstIndex < 0 || secondIndex < 0 || firstIndex >= secondIndex {
		t.Fatalf("events %v do not place %q before %q", events, first, second)
	}
}

func eventIndex(events []string, target string) int {
	for i, event := range events {
		if event == target {
			return i
		}
	}
	return -1
}
