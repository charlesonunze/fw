package fw

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"
)

const (
	healthCheckTimeout         = 5 * time.Second
	optionalHealthCheckTimeout = time.Second
	// healthCacheTTL is how long a completed evaluation answers new callers
	// before the next one starts.
	healthCacheTTL = time.Second

	moduleHealthKind  = "module"
	serviceHealthKind = "service"
)

type healthComponent struct {
	kind string
	name string
}

// HealthReport is the sanitized application health state exposed to transports.
// Healthy reports whether the application is ready to accept traffic. Degraded
// reports that an optional readiness service is unhealthy. Module and service
// errors are omitted and logged only when their health state changes.
type HealthReport struct {
	Healthy  bool
	Degraded bool
	Modules  map[string]bool
	Services map[string]bool
}

type healthCheck struct {
	component healthComponent
	optional  bool
	check     func(context.Context) error
}

type healthResult struct {
	component healthComponent
	err       error
}

// healthRun is one evaluation of every health check. Callers that ask for
// health while it is in flight, or shortly after it completes, share it.
type healthRun struct {
	requiredDeadline time.Time
	optionalDeadline time.Time
	requiredDone     chan struct{} // closed once every required check has a result
	done             chan struct{} // closed once every check has a result
	completedAt      time.Time     // guarded by healthEvaluator.mu

	mu      sync.Mutex
	results map[healthComponent]error
}

func newHealthRun(start time.Time) *healthRun {
	return &healthRun{
		requiredDeadline: start.Add(healthCheckTimeout),
		optionalDeadline: start.Add(optionalHealthCheckTimeout),
		requiredDone:     make(chan struct{}),
		done:             make(chan struct{}),
		results:          make(map[healthComponent]error),
	}
}

// setResult keeps the first result of a component, so a check that ends after
// its deadline stays timed out.
func (r *healthRun) setResult(component healthComponent, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.results[component]; !exists {
		r.results[component] = err
	}
}

// timeOut ends the wait for every pending check.
func (r *healthRun) timeOut(pending map[healthComponent]struct{}) {
	for component := range pending {
		r.setResult(component, context.DeadlineExceeded)
	}
	clear(pending)
}

func (r *healthRun) snapshot() map[healthComponent]error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.results)
}

// healthEvaluator runs an App's health checks. Concurrent callers share one
// evaluation, and a completed evaluation answers new callers for cacheTTL.
// Checks run concurrently on a context detached from callers, so a caller that
// gives up neither cancels them nor records a transition. A check still running
// from an earlier evaluation is never started twice, so a check that ignores
// cancellation holds at most one goroutine.
type healthEvaluator struct {
	logger   *slog.Logger
	cacheTTL time.Duration

	// ctx is cancelled when shutdown begins, which cancels checks in flight.
	ctx    context.Context
	cancel context.CancelFunc
	// workers tracks check goroutines and evaluation coordinators, including
	// checks that outlived their evaluation.
	workers sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	current *healthRun
	last    *healthRun
	running map[healthComponent]struct{}
	states  map[healthComponent]string // the last error's text, or "" when healthy
}

func newHealthEvaluator(logger *slog.Logger) *healthEvaluator {
	ctx, cancel := context.WithCancel(context.Background())
	return &healthEvaluator{
		logger:   logger,
		cacheTTL: healthCacheTTL,
		ctx:      ctx,
		cancel:   cancel,
		running:  make(map[healthComponent]struct{}),
		states:   make(map[healthComponent]string),
	}
}

func (a *App) evaluateHealth(ctx context.Context) HealthReport {
	checks := a.healthChecks()
	if ctx.Err() != nil {
		return a.healthReport(checks, nil, false)
	}

	run := a.health.acquire(checks)
	select {
	case <-run.requiredDone:
	case <-ctx.Done():
		return a.healthReport(checks, run.snapshot(), false)
	}
	waitForOptionalHealth(ctx, run)
	return a.healthReport(checks, run.snapshot(), true)
}

func (a *App) healthChecks() []healthCheck {
	checks := make([]healthCheck, 0, len(a.modules)+len(a.applicationServices))
	for _, module := range a.modules {
		checks = append(checks, healthCheck{
			component: healthComponent{kind: moduleHealthKind, name: string(module.Name())},
			check:     module.Health,
		})
	}
	for _, service := range a.applicationServices {
		checks = append(checks, healthCheck{
			component: healthComponent{kind: serviceHealthKind, name: service.Name()},
			optional:  service.optional,
			check:     service.Health,
		})
	}
	return checks
}

// healthReport builds a report from results, in which a component without a
// result is unhealthy. requiredComplete is false when the caller stopped
// waiting before every required check had a result.
func (a *App) healthReport(checks []healthCheck, results map[healthComponent]error, requiredComplete bool) HealthReport {
	report := HealthReport{
		Healthy:  requiredComplete && a.running(),
		Modules:  make(map[string]bool, len(a.modules)),
		Services: make(map[string]bool, len(a.applicationServices)),
	}
	for _, check := range checks {
		err, ok := results[check.component]
		healthy := ok && err == nil
		if check.component.kind == moduleHealthKind {
			report.Modules[check.component.name] = healthy
		} else {
			report.Services[check.component.name] = healthy
		}
		switch {
		case healthy:
		case check.optional:
			report.Degraded = true
		default:
			report.Healthy = false
		}
	}
	return report
}

// waitForOptionalHealth waits for optional results until the run's optional
// deadline. When half of the caller's remaining deadline comes first, it stops
// there instead, leaving the caller time to deliver its response.
func waitForOptionalHealth(ctx context.Context, run *healthRun) {
	var limit <-chan time.Time
	if deadline, ok := ctx.Deadline(); ok {
		if patience := time.Until(deadline) / 2; patience < time.Until(run.optionalDeadline) {
			timer := time.NewTimer(patience)
			defer timer.Stop()
			limit = timer.C
		}
	}
	select {
	case <-run.done:
	case <-limit:
	case <-ctx.Done():
	}
}

// acquire returns the evaluation that answers a caller: a recently completed
// one, the one in flight, or a new one.
func (e *healthEvaluator) acquire(checks []healthCheck) *healthRun {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.last != nil && (e.closed || time.Since(e.last.completedAt) < e.cacheTTL) {
		return e.last
	}
	if e.current != nil {
		return e.current
	}
	run := newHealthRun(time.Now())
	if e.closed {
		// Shutdown has begun and no evaluation has completed: report every
		// component unknown, and therefore unhealthy.
		close(run.requiredDone)
		close(run.done)
		return run
	}
	e.current = run
	e.start(run, checks)
	return run
}

// start launches the checks of run and the goroutine that collects their
// results. The caller must hold e.mu.
func (e *healthEvaluator) start(run *healthRun, checks []healthCheck) {
	results := make(chan healthResult, len(checks))
	required := make(map[healthComponent]struct{}, len(checks))
	optional := make(map[healthComponent]struct{})
	for _, check := range checks {
		if _, busy := e.running[check.component]; busy {
			// The check ignored cancellation in an earlier evaluation and is
			// still running. Report it timed out instead of starting a copy.
			run.setResult(check.component, context.DeadlineExceeded)
			continue
		}
		e.running[check.component] = struct{}{}
		pending, deadline := required, run.requiredDeadline
		if check.optional {
			pending, deadline = optional, run.optionalDeadline
		}
		pending[check.component] = struct{}{}
		e.workers.Go(func() { results <- e.runCheck(check, deadline) })
	}
	e.workers.Go(func() { e.collect(run, checks, required, optional, results) })
}

func (e *healthEvaluator) runCheck(check healthCheck, deadline time.Time) healthResult {
	ctx, cancel := context.WithDeadline(e.ctx, deadline)
	defer cancel()
	err := callSafely(func() error { return checkHealth(ctx, check.check) })

	// Release the check before reporting, so the next evaluation can run it.
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.running, check.component)
	return healthResult{component: check.component, err: err}
}

// collect gathers the results of run, timing out checks that miss their
// deadline. It records required results and releases waiting callers before
// the optional results are in.
func (e *healthEvaluator) collect(
	run *healthRun,
	checks []healthCheck,
	required, optional map[healthComponent]struct{},
	results <-chan healthResult,
) {
	requiredTimer := time.NewTimer(time.Until(run.requiredDeadline))
	defer requiredTimer.Stop()
	optionalTimer := time.NewTimer(time.Until(run.optionalDeadline))
	defer optionalTimer.Stop()

	next := func() {
		select {
		case result := <-results:
			run.setResult(result.component, result.err)
			delete(required, result.component)
			delete(optional, result.component)
		case <-requiredTimer.C:
			run.timeOut(required)
		case <-optionalTimer.C:
			run.timeOut(optional)
		}
	}
	for len(required) > 0 {
		next()
	}
	e.recordResults(run, checks, false)
	close(run.requiredDone)
	for len(optional) > 0 {
		next()
	}
	e.recordResults(run, checks, true)

	e.mu.Lock()
	run.completedAt = time.Now()
	e.current = nil
	if e.ctx.Err() == nil {
		e.last = run
	}
	e.mu.Unlock()
	close(run.done)
}

// recordResults logs health transitions for the required or optional checks
// of run. Results of an evaluation cancelled by shutdown are not recorded.
func (e *healthEvaluator) recordResults(run *healthRun, checks []healthCheck, optional bool) {
	if e.ctx.Err() != nil {
		return
	}
	results := run.snapshot()
	for _, check := range checks {
		if check.optional == optional {
			e.record(check.component, results[check.component])
		}
	}
}

// close stops new evaluations and cancels the checks in flight.
func (e *healthEvaluator) close() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.cancel()
}

// wait blocks until every health check goroutine has returned or ctx ends.
func (e *healthEvaluator) wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		e.workers.Wait()
		close(done)
	}()
	return waitForComponents(ctx, done, "health checks")
}

func checkHealth(ctx context.Context, check func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

// record logs a component whose health differs from the last time.
func (e *healthEvaluator) record(component healthComponent, healthErr error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	previous := e.states[component]
	current := ""
	if healthErr != nil {
		current = healthErr.Error()
	}
	e.states[component] = current

	kind := component.kind
	attrs := []any{kind, component.name, "error", healthErr}
	var panicErr *PanicError
	if errors.As(healthErr, &panicErr) {
		attrs = append(attrs, "stack", string(panicErr.Stack))
	}
	switch {
	case healthErr != nil && previous == "":
		e.logger.Warn(kind+" became unhealthy", attrs...)
	case healthErr != nil && previous != current:
		e.logger.Warn(kind+" health error changed", attrs...)
	case healthErr == nil && previous != "":
		e.logger.Info(kind+" recovered", kind, component.name)
	}
}
