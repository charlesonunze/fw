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

type componentHealthState struct {
	errorMessage string
}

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

func (r *healthRun) setResult(component healthComponent, err error) {
	r.mu.Lock()
	r.results[component] = err
	r.mu.Unlock()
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
	states  map[healthComponent]componentHealthState
}

func newHealthEvaluator() *healthEvaluator {
	ctx, cancel := context.WithCancel(context.Background())
	return &healthEvaluator{
		cacheTTL: healthCacheTTL,
		ctx:      ctx,
		cancel:   cancel,
		running:  make(map[healthComponent]struct{}),
		states:   make(map[healthComponent]componentHealthState),
	}
}

func (a *App) evaluateHealth(ctx context.Context) HealthReport {
	checks := a.healthChecks()
	if ctx.Err() != nil {
		return a.healthReport(checks, nil, false)
	}

	run := a.health.acquire(checks, a.logger)
	select {
	case <-run.requiredDone:
	case <-ctx.Done():
		return a.healthReport(checks, run.snapshot(), false)
	}
	waitForOptionalHealth(ctx, run)
	return a.healthReport(checks, run.snapshot(), true)
}

func (a *App) healthChecks() []healthCheck {
	checks := make([]healthCheck, 0, len(a.modules)+len(a.preRegistered))
	for _, module := range a.modules {
		checks = append(checks, healthCheck{
			component: healthComponent{kind: moduleHealthKind, name: string(module.Name())},
			check:     module.Health,
		})
	}
	for _, service := range a.preRegistered {
		name := service.Name()
		_, optional := a.optionalReadiness[name]
		checks = append(checks, healthCheck{
			component: healthComponent{kind: serviceHealthKind, name: name},
			optional:  optional,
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
		Healthy:  requiredComplete && a.ready.Load(),
		Modules:  make(map[string]bool, len(a.modules)),
		Services: make(map[string]bool, len(a.preRegistered)),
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
	select {
	case <-run.done:
		return
	default:
	}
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
func (e *healthEvaluator) acquire(checks []healthCheck, logger *slog.Logger) *healthRun {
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
	e.start(run, checks, logger)
	return run
}

// start launches the checks of run and the goroutine that collects their
// results. The caller must hold e.mu.
func (e *healthEvaluator) start(run *healthRun, checks []healthCheck, logger *slog.Logger) {
	results := make(chan healthResult, len(checks))
	pending := make(map[healthComponent]bool, len(checks)) // value reports an optional check
	for _, check := range checks {
		if _, busy := e.running[check.component]; busy {
			// The check ignored cancellation in an earlier evaluation and is
			// still running. Report it timed out instead of starting a copy.
			run.setResult(check.component, context.DeadlineExceeded)
			continue
		}
		e.running[check.component] = struct{}{}
		pending[check.component] = check.optional
		deadline := run.requiredDeadline
		if check.optional {
			deadline = run.optionalDeadline
		}
		e.workers.Add(1)
		go e.runCheck(check, deadline, results)
	}
	e.workers.Add(1)
	go e.collect(run, checks, pending, results, logger)
}

func (e *healthEvaluator) runCheck(check healthCheck, deadline time.Time, results chan<- healthResult) {
	defer e.workers.Done()
	ctx, cancel := context.WithDeadline(e.ctx, deadline)
	err := callSafely(func() error { return checkHealth(ctx, check.check) })
	cancel()

	// Release the check before reporting, so the next evaluation can run it.
	e.mu.Lock()
	delete(e.running, check.component)
	e.mu.Unlock()
	results <- healthResult{component: check.component, err: err}
}

// collect gathers the results of run, timing out checks that miss their
// deadline. It records required results and releases waiting callers before
// the optional results are in.
func (e *healthEvaluator) collect(
	run *healthRun,
	checks []healthCheck,
	pending map[healthComponent]bool,
	results <-chan healthResult,
	logger *slog.Logger,
) {
	defer e.workers.Done()
	var requiredPending, optionalPending int
	for _, optional := range pending {
		if optional {
			optionalPending++
		} else {
			requiredPending++
		}
	}
	optionalTimer := time.NewTimer(time.Until(run.optionalDeadline))
	defer optionalTimer.Stop()
	requiredTimer := time.NewTimer(time.Until(run.requiredDeadline))
	defer requiredTimer.Stop()

	expire := func(optional bool) {
		for component, isOptional := range pending {
			if isOptional == optional {
				delete(pending, component)
				run.setResult(component, context.DeadlineExceeded)
			}
		}
	}
	requiredRecorded := false
	recordRequired := func() {
		if requiredRecorded || requiredPending > 0 {
			return
		}
		requiredRecorded = true
		e.recordResults(logger, run, checks, false)
		close(run.requiredDone)
	}

	recordRequired()
	for requiredPending > 0 || optionalPending > 0 {
		select {
		case result := <-results:
			optional, ok := pending[result.component]
			if !ok {
				continue // arrived after its deadline
			}
			delete(pending, result.component)
			run.setResult(result.component, result.err)
			if optional {
				optionalPending--
			} else {
				requiredPending--
			}
		case <-optionalTimer.C:
			expire(true)
			optionalPending = 0
		case <-requiredTimer.C:
			expire(false)
			requiredPending = 0
		}
		recordRequired()
	}
	e.recordResults(logger, run, checks, true)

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
func (e *healthEvaluator) recordResults(logger *slog.Logger, run *healthRun, checks []healthCheck, optional bool) {
	if e.ctx.Err() != nil {
		return
	}
	results := run.snapshot()
	for _, check := range checks {
		if check.optional == optional {
			e.record(logger, check.component.kind, check.component.name, results[check.component])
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

func (e *healthEvaluator) record(logger *slog.Logger, kind, name string, healthErr error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	component := healthComponent{kind: kind, name: name}
	previous, observed := e.states[component]
	current := componentHealthState{}
	if healthErr != nil {
		current.errorMessage = healthErr.Error()
	}

	attrs := []any{kind, name, "error", healthErr}
	var panicErr *PanicError
	if errors.As(healthErr, &panicErr) {
		attrs = append(attrs, "stack", string(panicErr.Stack))
	}
	switch {
	case healthErr != nil && (!observed || previous.errorMessage == ""):
		logger.Warn(kind+" became unhealthy", attrs...)
	case healthErr != nil && previous.errorMessage != current.errorMessage:
		logger.Warn(kind+" health error changed", attrs...)
	case healthErr == nil && observed && previous.errorMessage != "":
		logger.Info(kind+" recovered", kind, name)
	}

	e.states[component] = current
}
