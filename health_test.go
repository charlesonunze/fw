package fw

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestHealthSanitizesErrorsAndLogsTransitions(t *testing.T) {
	var moduleErr, serviceErr error
	module := &fakeModule{name: "health", health: func(context.Context) error { return moduleErr }}
	service := &fakeService{name: "postgres", health: func(context.Context) error { return serviceErr }}
	logger := &logRecorder{}
	app := New(Config{Logger: slog.New(logger)})
	app.health.cacheTTL = 0
	registerService(t, app, service)
	app.RegisterModules(module)
	markRunning(app)

	if initial := app.evaluateHealth(context.Background()); !initial.Healthy {
		t.Fatal("initial health report is degraded")
	}
	if got := len(logger.snapshot()); got != 0 {
		t.Fatalf("initial healthy check logged %d entries, want 0", got)
	}

	moduleErr = errors.New("database unavailable: password=secret")
	report := app.evaluateHealth(context.Background())
	if report.Healthy || report.Modules[string(module.Name())] {
		t.Fatalf("health report = %+v, want degraded module", report)
	}

	entries := logger.snapshot()
	assertHealthLog(t, entries, 0, "warn", "module became unhealthy", moduleErr.Error())

	serviceErr = errors.New("connection failed: password=secret")
	app.evaluateHealth(context.Background())
	entries = logger.snapshot()
	assertHealthLog(t, entries, 1, "warn", "service became unhealthy", serviceErr.Error())

	moduleErr = errors.New("cache unavailable")
	app.evaluateHealth(context.Background())
	entries = logger.snapshot()
	assertHealthLog(t, entries, 2, "warn", "module health error changed", moduleErr.Error())

	moduleErr = nil
	report = app.evaluateHealth(context.Background())
	if report.Healthy || !report.Modules[string(module.Name())] || report.Services[service.Name()] {
		t.Fatalf("partially recovered health report = %+v", report)
	}
	entries = logger.snapshot()
	assertHealthLog(t, entries, 3, "info", "module recovered", "")

	serviceErr = nil
	if recovered := app.evaluateHealth(context.Background()); !recovered.Healthy {
		t.Fatalf("recovered health report = %+v", recovered)
	}
	entries = logger.snapshot()
	assertHealthLog(t, entries, 4, "info", "service recovered", "")

	app.evaluateHealth(context.Background())
	if got := len(logger.snapshot()); got != 5 {
		t.Fatalf("log entries after unchanged recovery = %d, want 5", got)
	}
}

func TestHealthTransitionTrackingIsConcurrent(t *testing.T) {
	logger := &logRecorder{}
	healthErr := errors.New("database unavailable")
	app := New(Config{Logger: slog.New(logger)})
	app.RegisterModules(&fakeModule{name: "health", health: func(context.Context) error { return healthErr }})
	markRunning(app)

	const checks = 100
	var unhealthy atomic.Int64
	var wg sync.WaitGroup
	wg.Add(checks)
	for range checks {
		go func() {
			defer wg.Done()
			if !app.evaluateHealth(context.Background()).Healthy {
				unhealthy.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := unhealthy.Load(); got != checks {
		t.Fatalf("unhealthy reports = %d, want %d", got, checks)
	}
	entries := logger.snapshot()
	if len(entries) != 1 {
		t.Fatalf("concurrent transition logs = %d, want 1", len(entries))
	}
	assertHealthLog(t, entries, 0, "warn", "module became unhealthy", healthErr.Error())
}

func TestOptionalReadinessDegradesWithoutBlockingReadiness(t *testing.T) {
	logger := &logRecorder{}
	healthErr := errors.New("redis unavailable: password=secret")
	service := &fakeService{name: "cache", health: func(context.Context) error { return healthErr }}
	app := New(Config{Logger: slog.New(logger)})
	app.health.cacheTTL = 0
	registerService(t, app, service, OptionalReadiness())
	markRunning(app)

	report := app.evaluateHealth(context.Background())
	if !report.Healthy || !report.Degraded || report.Services[service.Name()] {
		t.Fatalf("optional service health report = %+v, want ready and degraded", report)
	}
	entries := logger.snapshot()
	assertHealthLog(t, entries, 0, "warn", "service became unhealthy", healthErr.Error())

	healthErr = nil
	report = app.evaluateHealth(context.Background())
	if !report.Healthy || report.Degraded || !report.Services[service.Name()] {
		t.Fatalf("recovered optional service health report = %+v, want healthy", report)
	}
	entries = logger.snapshot()
	assertHealthLog(t, entries, 1, "info", "service recovered", "")
}

func TestHealthChecksRunConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var checked atomic.Int64
		app := New(Config{Logger: slog.New(&logRecorder{})})
		app.RegisterModules(&fakeModule{name: "health", health: func(ctx context.Context) error {
			checked.Add(1)
			time.Sleep(300 * time.Millisecond)
			return ctx.Err()
		}})
		for name, delay := range map[string]time.Duration{"postgres": 500 * time.Millisecond, "redis": 400 * time.Millisecond} {
			service := &fakeService{name: name, health: func(ctx context.Context) error {
				checked.Add(1)
				time.Sleep(delay)
				return ctx.Err()
			}}
			registerService(t, app, service)
		}
		markRunning(app)

		start := time.Now()
		if report := app.evaluateHealth(t.Context()); !report.Healthy || report.Degraded {
			t.Fatalf("health report = %+v, want healthy", report)
		}
		if got := checked.Load(); got != 3 {
			t.Fatalf("checks run = %d, want 3", got)
		}
		if elapsed := time.Since(start); elapsed != 500*time.Millisecond {
			t.Fatalf("health evaluation took %s, want the slowest check's 500ms", elapsed)
		}
	})
}

func TestOptionalChecksRunAlongsideRequiredChecks(t *testing.T) {
	for _, requiredHealthy := range []bool{true, false} {
		t.Run(fmt.Sprintf("requiredHealthy=%t", requiredHealthy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var checked atomic.Int64
				app := New(Config{Logger: slog.New(&logRecorder{})})
				app.RegisterModules(&fakeModule{name: "health", health: func(ctx context.Context) error {
					checked.Add(1)
					return ctx.Err()
				}})
				postgres := &fakeService{name: "postgres", health: func(ctx context.Context) error {
					checked.Add(1)
					time.Sleep(500 * time.Millisecond)
					if !requiredHealthy {
						return errors.New("postgres unavailable")
					}
					return ctx.Err()
				}}
				registerService(t, app, postgres)
				for _, name := range []string{"cache", "search"} {
					service := &fakeService{name: name, health: func(ctx context.Context) error {
						checked.Add(1)
						<-ctx.Done()
						return ctx.Err()
					}}
					registerService(t, app, service, OptionalReadiness())
				}
				markRunning(app)

				start := time.Now()
				report := app.evaluateHealth(t.Context())
				if report.Healthy != requiredHealthy || !report.Degraded ||
					!report.Modules["health"] || report.Services["postgres"] != requiredHealthy ||
					report.Services["cache"] || report.Services["search"] || len(report.Services) != 3 {
					t.Fatalf("health report = %+v", report)
				}
				if got := checked.Load(); got != 4 {
					t.Fatalf("checks run = %d, want all 4", got)
				}
				if elapsed := time.Since(start); elapsed != time.Second {
					t.Fatalf("health evaluation took %s, want the 1s optional budget", elapsed)
				}
			})
		})
	}
}

func TestHealthOptionalBudgetLeavesTimeForResponse(t *testing.T) {
	tests := []struct {
		name          string
		callerTimeout time.Duration
		requiredDelay time.Duration
		want          time.Duration
	}{
		{name: "default", callerTimeout: 10 * time.Second, want: time.Second},
		{name: "short caller deadline", callerTimeout: 800 * time.Millisecond, want: 400 * time.Millisecond},
		// The optional check timed out while the required check was running.
		{name: "slow required check", callerTimeout: 10 * time.Second, requiredDelay: 4 * time.Second, want: 4 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				app := New(Config{Logger: slog.New(&logRecorder{})})
				app.RegisterModules(&fakeModule{name: "health", health: func(ctx context.Context) error {
					time.Sleep(tt.requiredDelay)
					return ctx.Err()
				}})
				service := &fakeService{name: "cache", health: func(ctx context.Context) error {
					<-ctx.Done()
					return nil // A late nil result must not count as healthy.
				}}
				registerService(t, app, service, OptionalReadiness())
				markRunning(app)
				ctx, cancel := context.WithTimeout(t.Context(), tt.callerTimeout)
				defer cancel()

				start := time.Now()
				report := app.evaluateHealth(ctx)
				if !report.Healthy || !report.Degraded || report.Services["cache"] {
					t.Fatalf("health report = %+v, want ready and degraded", report)
				}
				if elapsed := time.Since(start); elapsed != tt.want {
					t.Fatalf("health evaluation took %s, want %s", elapsed, tt.want)
				}
				if err := ctx.Err(); err != nil {
					t.Fatalf("optional check exhausted caller deadline: %v", err)
				}
				drainHealth(t, app)
			})
		})
	}
}

// A caller that gives up used to cancel the checks and log every component as
// unhealthy (audit probe A).
func TestHealthCallerCancellationRecordsNoTransition(t *testing.T) {
	t.Run("before evaluation", func(t *testing.T) {
		var checked atomic.Int64
		logger := &logRecorder{}
		app := New(Config{Logger: slog.New(logger)})
		app.RegisterModules(&fakeModule{name: "health", health: func(context.Context) error {
			checked.Add(1)
			return nil
		}})
		markRunning(app)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		if report := app.evaluateHealth(ctx); report.Healthy || report.Modules["health"] {
			t.Fatalf("cancelled caller report = %+v, want unhealthy", report)
		}
		if got := checked.Load(); got != 0 {
			t.Fatalf("checks run for a cancelled caller = %d, want 0", got)
		}
		if entries := logger.snapshot(); len(entries) != 0 {
			t.Fatalf("logs = %+v, want none", entries)
		}
	})
	t.Run("during evaluation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logger := &logRecorder{}
			app := New(Config{Logger: slog.New(logger)})
			release := make(chan struct{})
			app.RegisterModules(&fakeModule{name: "health", health: func(ctx context.Context) error {
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}})
			markRunning(app)
			ctx, cancel := context.WithCancel(t.Context())
			reports := make(chan HealthReport, 1)
			go func() { reports <- app.evaluateHealth(ctx) }()
			synctest.Wait()
			cancel()
			if report := <-reports; report.Healthy {
				t.Fatalf("cancelled caller report = %+v, want unhealthy", report)
			}

			// The caller's cancellation did not cancel the check, so the next
			// caller gets its result.
			close(release)
			if report := app.evaluateHealth(t.Context()); !report.Healthy {
				t.Fatalf("next report = %+v, want healthy", report)
			}
			if entries := logger.snapshot(); len(entries) != 0 {
				t.Fatalf("logs = %+v, want no transitions", entries)
			}
		})
	})
}

func TestHealthRequiredTimeoutAffectsOnlyThatCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := New(Config{Logger: slog.New(&logRecorder{})})
		app.RegisterModules(&fakeModule{name: "health", health: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}})
		var checked atomic.Int64
		for _, name := range []string{"cache", "postgres"} {
			service := &fakeService{name: name, health: func(context.Context) error {
				checked.Add(1)
				return nil
			}}
			var options []RegistrationOption
			if name == "cache" {
				options = append(options, OptionalReadiness())
			}
			registerService(t, app, service, options...)
		}
		markRunning(app)
		start := time.Now()
		report := app.evaluateHealth(t.Context())
		if report.Healthy || report.Degraded || report.Modules["health"] ||
			!report.Services["postgres"] || !report.Services["cache"] || len(report.Services) != 2 {
			t.Fatalf("timed-out health report = %+v", report)
		}
		if got := checked.Load(); got != 2 {
			t.Fatalf("other checks run = %d, want 2", got)
		}
		if elapsed := time.Since(start); elapsed != healthCheckTimeout {
			t.Fatalf("health evaluation took %s, want the %s required budget", elapsed, healthCheckTimeout)
		}
	})
}

func TestHealthOptionalTimeoutLogsOnlyTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &logRecorder{}
		app := New(Config{Logger: slog.New(logger)})
		app.health.cacheTTL = 0
		service := &fakeService{name: "cache", health: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		registerService(t, app, service, OptionalReadiness())
		markRunning(app)
		for range 2 {
			app.evaluateHealth(t.Context())
		}
		entries := logger.snapshot()
		if len(entries) != 1 {
			t.Fatalf("timeout log entries = %d, want 1", len(entries))
		}
		assertHealthLog(t, entries, 0, "warn", "service became unhealthy", context.DeadlineExceeded.Error())

		settleHealth(app)
		service.health = nil
		for range 2 {
			if report := app.evaluateHealth(t.Context()); !report.Healthy || report.Degraded {
				t.Fatalf("recovered report = %+v", report)
			}
		}
		entries = logger.snapshot()
		if len(entries) != 2 {
			t.Fatalf("recovery log entries = %d, want 2", len(entries))
		}
		assertHealthLog(t, entries, 1, "info", "service recovered", "")
	})
}

func assertHealthLog(t *testing.T, entries []logEntry, index int, level, msg, healthErr string) {
	t.Helper()
	if len(entries) <= index {
		t.Fatalf("log entry %d missing from %+v", index, entries)
	}
	entry := entries[index]
	if entry.level != level || entry.msg != msg {
		t.Fatalf("log entry %d = %s %q, want %s %q", index, entry.level, entry.msg, level, msg)
	}
	if healthErr != "" && fmt.Sprint(entry.attrs["error"]) != healthErr {
		t.Fatalf("log entry %d does not contain error %q: %+v", index, healthErr, entry.attrs)
	}
}

// Every probe used to call every dependency (audit probe B2).
func TestConcurrentProbesShareOneEvaluation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		release := make(chan struct{})
		app := New(Config{Logger: slog.New(&logRecorder{})})
		service := &fakeService{name: "postgres", health: func(ctx context.Context) error {
			calls.Add(1)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		registerService(t, app, service)
		markRunning(app)

		const probes = 200
		var healthy atomic.Int64
		var wg sync.WaitGroup
		for range probes {
			wg.Go(func() {
				if app.evaluateHealth(t.Context()).Healthy {
					healthy.Add(1)
				}
			})
		}
		synctest.Wait()
		close(release)
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("dependency calls for %d concurrent probes = %d, want 1", probes, got)
		}
		if got := healthy.Load(); got != probes {
			t.Fatalf("healthy reports = %d, want %d", got, probes)
		}
	})
}

func TestHealthResultIsReusedBriefly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int64
		app := New(Config{Logger: slog.New(&logRecorder{})})
		service := &fakeService{name: "postgres", health: func(context.Context) error {
			calls.Add(1)
			return nil
		}}
		registerService(t, app, service)

		app.evaluateHealth(t.Context())
		time.Sleep(healthCacheTTL - time.Millisecond)
		app.evaluateHealth(t.Context())
		if got := calls.Load(); got != 1 {
			t.Fatalf("dependency calls within the cache window = %d, want 1", got)
		}
		time.Sleep(time.Millisecond)
		app.evaluateHealth(t.Context())
		if got := calls.Load(); got != 2 {
			t.Fatalf("dependency calls after the cache window = %d, want 2", got)
		}
	})
}

func TestReadinessFollowsAppState(t *testing.T) {
	app := New(Config{Logger: slog.New(&logRecorder{})})
	app.RegisterModules(&fakeModule{name: "health"})
	for _, state := range []appState{
		appStateNew, appStateStarting, appStateRunning, appStateStopping, appStateClosed, appStateAborted,
	} {
		app.transition(state)
		// The module's result comes from the cache after the first time.
		report := app.evaluateHealth(t.Context())
		if ready := state == appStateRunning; report.Healthy != ready || !report.Modules["health"] {
			t.Errorf("health report of an app that is %s = %+v, want ready = %t", state, report, ready)
		}
	}
}

func TestStuckHealthCheckHoldsOneGoroutine(t *testing.T) {
	for _, test := range []struct {
		name    string
		options []RegistrationOption
	}{
		{name: "required"},
		{name: "optional", options: []RegistrationOption{OptionalReadiness()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int64
				release := make(chan struct{})
				// Released last, and also when an assertion fails, so the bubble
				// can exit and the failure is reported.
				defer close(release)
				logger := &logRecorder{}
				app := New(Config{Logger: slog.New(logger)})
				app.health.cacheTTL = 0
				service := &fakeService{name: "postgres", health: func(context.Context) error {
					calls.Add(1)
					<-release // ignores cancellation
					return nil
				}}
				registerService(t, app, service, test.options...)

				markRunning(app)
				before := healthGoroutines()
				for range 50 {
					if report := app.evaluateHealth(t.Context()); report.Services[service.Name()] {
						t.Fatalf("stuck check report = %+v, want an unhealthy service", report)
					}
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("stuck check started %d times, want 1", got)
				}
				synctest.Wait() // let each evaluation's collector exit
				if left := healthGoroutines() - before; left > 1 {
					t.Fatalf("health goroutines left behind by 50 probes = %d, want at most 1", left)
				}
				entries := logger.snapshot()
				if len(entries) != 1 {
					t.Fatalf("log entries = %+v, want one transition", entries)
				}
				assertHealthLog(t, entries, 0, "warn", "service became unhealthy", context.DeadlineExceeded.Error())
			})
		})
	}
}

func TestHealthResultAfterDeadlineIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := &logRecorder{}
		app := New(Config{Logger: slog.New(logger)})
		app.RegisterModules(&fakeModule{name: "health", health: func(context.Context) error {
			time.Sleep(4 * time.Second)
			return nil
		}})
		service := &fakeService{name: "postgres", health: func(context.Context) error {
			time.Sleep(2 * time.Second) // ignores its deadline of one second
			return errors.New("too late")
		}}
		registerService(t, app, service, OptionalReadiness())
		markRunning(app)

		if report := app.evaluateHealth(t.Context()); !report.Healthy || !report.Degraded {
			t.Fatalf("health report = %+v, want ready and degraded", report)
		}
		drainHealth(t, app)
		entries := logger.snapshot()
		if len(entries) != 1 {
			t.Fatalf("log entries = %+v, want one", entries)
		}
		assertHealthLog(t, entries, 0, "warn", "service became unhealthy", context.DeadlineExceeded.Error())
	})
}

func TestHealthCheckPanicReportsUnhealthy(t *testing.T) {
	logger := &logRecorder{}
	app := New(Config{Logger: slog.New(logger)})
	app.RegisterModules(&fakeModule{name: "health", health: func(context.Context) error {
		panic("boom")
	}})
	markRunning(app)

	if report := app.evaluateHealth(t.Context()); report.Healthy || report.Modules["health"] {
		t.Fatalf("health report = %+v, want the panicking module unhealthy", report)
	}
	entries := logger.snapshot()
	assertHealthLog(t, entries, 0, "warn", "module became unhealthy", "panic: boom")
	if stack := fmt.Sprint(entries[0].attrs["stack"]); !strings.Contains(stack, "health_test.go") {
		t.Fatalf("transition log stack = %q, want the panicking frame", stack)
	}
}

func TestShutdownCancelsHealthChecksBeforeClosingModules(t *testing.T) {
	events := &eventRecorder{}
	started := make(chan struct{})
	logger := &logRecorder{}
	app := New(Config{Logger: slog.New(logger)})
	app.RegisterModules(&fakeModule{
		name: "probed",
		health: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			events.add("health check cancelled")
			return ctx.Err()
		},
		close: func() error {
			events.add("close module")
			return nil
		},
	})
	stop := startRunningApp(t, app)

	reports := make(chan HealthReport, 1)
	go func() { reports <- app.evaluateHealth(context.Background()) }()
	waitForSignal(t, started, "health check")
	if err := stop(); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if report := <-reports; report.Healthy {
		t.Fatalf("report during shutdown = %+v, want unhealthy", report)
	}
	if got, want := events.snapshot(), []string{"health check cancelled", "close module"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for _, entry := range logger.snapshot() {
		if entry.msg == "module became unhealthy" {
			t.Fatalf("shutdown logged a health transition: %+v", entry)
		}
	}
}

// markRunning makes app count as running, so that its health depends only on
// its checks. Components must be registered before.
func markRunning(app *App) {
	app.lifecycleMu.Lock()
	defer app.lifecycleMu.Unlock()
	app.state = appStateRunning
}

// drainHealth ends health evaluation for app and waits for its goroutines, so
// a synctest bubble can exit after a caller stopped waiting early.
func drainHealth(t *testing.T, app *App) {
	t.Helper()
	app.health.close()
	if err := app.health.wait(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// healthGoroutines counts the goroutines running health evaluation code. It
// reads stacks, so unrelated goroutines, such as the runtime's finalizer
// goroutine, never count, as they would with runtime.NumGoroutine.
func healthGoroutines() int {
	buf := make([]byte, 64<<10)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "(*healthEvaluator)") {
			count++
		}
	}
	return count
}

// settleHealth waits for every health goroutine of app, so a test can change
// its fixtures without racing with checks that outlived an evaluation.
func settleHealth(app *App) {
	app.health.workers.Wait()
}
