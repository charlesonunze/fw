package fw

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

var errStopRequested = errors.New("fw: stop requested")

// ErrShutdownIncomplete means fw could not confirm that all work stopped.
// Remaining resources and finalizers are left open for process-level termination.
var ErrShutdownIncomplete = errors.New("fw: shutdown incomplete")

type appState string

const (
	appStateNew      appState = "new"
	appStateStarting appState = "starting"
	appStateRunning  appState = "running"
	appStateStopping appState = "stopping"
	appStateClosed   appState = "closed"
	appStateAborted  appState = "aborted"
)

// Start initializes the application, runs configured transports and background
// components, and blocks until ctx is cancelled, Stop is called, or a component
// fails. With no transports configured, Start runs a worker-only application.
// An App can be started only once.
//
// A panic in a hook, runner or transport that fw calls is recovered, logged with
// its stack, and handled like an error returned by that code; see PanicError.
//
// The caller reports returned errors; fw logs lifecycle events and operational
// warnings, not the terminal result. Use stderr or a logger that outlives the app:
// managed logging services may already be closed when Start returns.
func (a *App) Start(ctx context.Context) error {
	if ctx == nil {
		return errors.New("fw: start context is nil")
	}

	runtimeCtx, cancelRuntime := context.WithCancelCause(ctx)
	defer cancelRuntime(nil)
	if err := a.beginStart(cancelRuntime); err != nil {
		return err
	}

	if err := a.setup(); err != nil {
		return a.shutdownStartup(shutdownTrigger{cause: err}, err, nil)
	}
	if trigger, ok := a.pendingShutdown(ctx); ok {
		return a.shutdownStartup(trigger, nil, nil)
	}

	if err := a.registerModules(); err != nil {
		return a.shutdownStartup(shutdownTrigger{cause: err}, err, nil)
	}
	if trigger, ok := a.pendingShutdown(ctx); ok {
		return a.shutdownStartup(trigger, nil, nil)
	}

	if err := a.initModules(runtimeCtx); err != nil {
		if trigger, ok := a.pendingShutdown(ctx); ok && cancellationError(runtimeCtx, err) {
			return a.shutdownStartup(trigger, nil, nil)
		}
		return a.shutdownStartup(shutdownTrigger{cause: err}, err, nil)
	}
	if trigger, ok := a.pendingShutdown(ctx); ok {
		return a.shutdownStartup(trigger, nil, nil)
	}

	transports, err := a.prepareTransports(runtimeCtx)
	if err != nil {
		return a.shutdownStartup(shutdownTrigger{cause: err}, err, transports)
	}
	if trigger, ok := a.pendingShutdown(ctx); ok {
		return a.shutdownStartup(trigger, nil, transports)
	}

	components := a.startComponents(runtimeCtx)
	trigger, ok := a.pendingShutdown(ctx)
	if !ok {
		a.transition(appStateRunning)
		trigger = a.waitForShutdown(ctx, components.failures)
	}
	return a.shutdownRunning(trigger, components)
}

// Stop requests graceful shutdown and waits for the Start call to finish it.
// It is safe to call concurrently and repeatedly. The first Stop context sets
// the shutdown deadline; later callers only control how long they wait. When
// terminal Finalizers are registered, their configured reserve remains inside
// that deadline rather than extending it.
// If stopping fails or a runner remains active, shutdown aborts without closing
// remaining resources. Subsequent Stop calls return the same shutdown result;
// they do not retry cleanup. Callbacks must honor their contexts.
// When Stop observes completed shutdown, it returns the same result as Start.
// Report that shared result from one caller, not both.
func (a *App) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("fw: stop context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.requestStop(ctx); err != nil {
		return err
	}
	select {
	case <-a.stopped:
		return a.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// requestStop makes the Start call shut down with ctx as its deadline, unless
// it's already shutting down.
func (a *App) requestStop(ctx context.Context) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.state == appStateNew {
		return errors.New("fw: application has not been started")
	}
	if a.stopContext != nil || (a.state != appStateStarting && a.state != appStateRunning) {
		return nil
	}
	a.stopContext = ctx
	close(a.stopCh)
	if a.state == appStateStarting {
		a.runtimeCancel(errStopRequested) // interrupts Init and Prepare
	}
	return nil
}

func (a *App) beginStart(cancelRuntime context.CancelCauseFunc) error {
	a.lifecycleMu.Lock()
	state := a.state
	if state == appStateNew {
		a.state = appStateStarting
		a.runtimeCancel = cancelRuntime
	}
	a.lifecycleMu.Unlock()
	if state != appStateNew {
		return fmt.Errorf("fw: application cannot start from %s state", state)
	}
	a.logTransition(appStateNew, appStateStarting)
	return nil
}

func (a *App) transition(next appState) {
	a.lifecycleMu.Lock()
	previous := a.state
	a.state = next
	a.lifecycleMu.Unlock()
	a.logTransition(previous, next)
}

func (a *App) logTransition(previous, next appState) {
	a.logger.Info("application state changed", "from", string(previous), "to", string(next))
}

// running reports whether startup has completed and shutdown hasn't begun.
func (a *App) running() bool {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	return a.state == appStateRunning
}

type shutdownTrigger struct {
	cause           error
	shutdownContext context.Context // nil unless Stop was called
}

// pendingShutdown reports whether Stop was called or parent has ended.
func (a *App) pendingShutdown(parent context.Context) (shutdownTrigger, bool) {
	select {
	case <-a.stopCh:
		return shutdownTrigger{cause: errStopRequested, shutdownContext: a.stopContext}, true
	default:
		cause := context.Cause(parent)
		return shutdownTrigger{cause: cause}, cause != nil
	}
}

func (a *App) waitForShutdown(parent context.Context, failures <-chan error) shutdownTrigger {
	select {
	case <-a.stopCh:
	case <-parent.Done():
	case err := <-failures:
		return shutdownTrigger{cause: err}
	}
	trigger, _ := a.pendingShutdown(parent)
	return trigger
}

// shutdownStartup ends a startup that failed or was interrupted. Runners have
// not started yet. Prepared transports and modules whose Init was attempted
// still get a chance to release partial startup work.
func (a *App) shutdownStartup(trigger shutdownTrigger, startupErr error, transports []Transport) error {
	ctx, workCtx, cancel := a.beginShutdown(trigger)
	defer cancel()

	err := a.stopTransports(workCtx, transports)
	if err == nil {
		err = a.health.wait(workCtx)
	}
	if err == nil {
		err = a.stopModules(workCtx, nil)
	}
	if err != nil {
		return a.abortShutdown(errors.Join(startupErr, err))
	}
	return a.finish(ctx, startupErr)
}

func (a *App) shutdownRunning(trigger shutdownTrigger, components *componentGroup) error {
	ctx, workCtx, cancel := a.beginShutdown(trigger)
	defer cancel()

	// Stop consumers completely before stopping any of their dependencies.
	// Health checks call into modules and services, so they finish first too.
	err := a.stopTransports(workCtx, a.transports)
	if err == nil {
		err = waitForComponents(workCtx, components.transportsDone, "transports")
	}
	if err == nil {
		err = a.health.wait(workCtx)
	}
	if err == nil {
		err = a.stopModules(workCtx, components.moduleDone)
	}
	if err == nil {
		err = a.stopApplicationServices(workCtx, components.serviceDone)
	}
	if err != nil {
		return a.abortShutdown(errors.Join(components.failureError(), err))
	}
	return a.finish(ctx, components.failureError())
}

// beginShutdown cancels the runtime context and the health checks. It returns
// the context that bounds the whole shutdown, and the one that bounds stopping:
// when there are Finalizers, that one ends earlier, to leave time for them.
func (a *App) beginShutdown(trigger shutdownTrigger) (ctx, workCtx context.Context, cancel func()) {
	a.transition(appStateStopping)
	a.health.close()
	a.runtimeCancel(trigger.cause)

	parent := trigger.shutdownContext
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancelAll := context.WithTimeout(parent, a.shutdownTimeout)
	if !slices.ContainsFunc(a.applicationServices, applicationService.finalizes) {
		return ctx, ctx, cancelAll
	}
	deadline, _ := ctx.Deadline()
	reserve := min(a.finalizationTimeout, time.Until(deadline)/2)
	workCtx, cancelWork := context.WithDeadline(ctx, deadline.Add(-reserve))
	return ctx, workCtx, func() {
		cancelWork()
		cancelAll()
	}
}

func cancellationError(ctx context.Context, err error) bool {
	if ctx.Err() == nil {
		return false
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Cause(ctx))
}

// finish closes everything once all work has stopped.
func (a *App) finish(ctx context.Context, err error) error {
	err = errors.Join(err, a.closeResources())
	a.transition(appStateClosed)

	if a.finalizationTimeout > 0 { // setup refuses a negative one, but shutdown still runs
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, a.finalizationTimeout)
		defer cancel()
	}
	return a.completeShutdown(errors.Join(err, a.finalizeApplicationServices(ctx)))
}

// abortShutdown leaves everything open, because something may still use it.
func (a *App) abortShutdown(err error) error {
	a.transition(appStateAborted)
	return a.completeShutdown(errors.Join(ErrShutdownIncomplete, err))
}

// completeShutdown hands the result of Start to every Stop call.
func (a *App) completeShutdown(err error) error {
	a.shutdownErr = err
	close(a.stopped)
	return err
}

func (a *App) stopModules(ctx context.Context, runners map[ModuleName]<-chan struct{}) error {
	for _, module := range slices.Backward(a.initializedModules) {
		name := module.Name()
		if stopper, ok := module.(Stopper); ok {
			a.logger.Info("stopping module", "module", name)
			if err := a.call("module", string(name), "Stop", func() error { return stopper.Stop(ctx) }); err != nil {
				return fmt.Errorf("fw: stop module %q: %w", name, err)
			}
		}
		if err := waitForComponents(ctx, runners[name], fmt.Sprintf("module runner %q", name)); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) stopApplicationServices(ctx context.Context, runners map[string]<-chan struct{}) error {
	for _, service := range slices.Backward(a.applicationServices) {
		name := service.Name()
		if stopper, ok := service.Service.(Stopper); ok && !service.finalizes() {
			a.logger.Info("stopping service", "service", name)
			if err := a.call("service", name, "Stop", func() error { return stopper.Stop(ctx) }); err != nil {
				return fmt.Errorf("fw: stop application service %q: %w", name, err)
			}
		}
		if err := waitForComponents(ctx, runners[name], fmt.Sprintf("application service runner %q", name)); err != nil {
			return err
		}
	}
	return nil
}

func waitForComponents(ctx context.Context, done <-chan struct{}, name string) error {
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		// Completion remains valid when both channels are ready.
		select {
		case <-done:
			return nil
		default:
			return fmt.Errorf("fw: wait for %s: %w", name, ctx.Err())
		}
	}
}

// prepareTransports returns the transports that it prepared, also when a later
// one fails.
func (a *App) prepareTransports(ctx context.Context) ([]Transport, error) {
	deps := TransportDeps{
		Modules: slices.Clone(a.modules),
		Logger:  a.logger,
		Health:  a.evaluateHealth,
	}
	for i, transport := range a.transports {
		name := transport.Name()
		a.logger.Info("preparing transport", "transport", name)
		if err := a.call("transport", name, "Prepare", func() error { return transport.Prepare(ctx, deps) }); err != nil {
			return a.transports[:i], fmt.Errorf("fw: prepare transport %q: %w", name, err)
		}
	}
	return a.transports, nil
}

// componentGroup tracks the running transports and Runners.
type componentGroup struct {
	failures chan error // has room for one from each component

	mu             sync.Mutex
	failureErrors  []error
	moduleDone     map[ModuleName]<-chan struct{}
	serviceDone    map[string]<-chan struct{}
	transportsDone chan struct{}
}

func (a *App) startComponents(ctx context.Context) *componentGroup {
	components := &componentGroup{
		failures:       make(chan error, len(a.transports)+len(a.modules)+len(a.applicationServices)),
		moduleDone:     make(map[ModuleName]<-chan struct{}),
		serviceDone:    make(map[string]<-chan struct{}),
		transportsDone: make(chan struct{}),
	}

	var transports sync.WaitGroup
	for _, transport := range a.transports {
		transports.Go(func() {
			name := transport.Name()
			a.logger.Info("starting transport", "transport", name)
			err := a.call("transport", name, "Run", func() error { return transport.Run(ctx) })
			components.recordEnd(ctx, name+" transport", err)
		})
	}
	go func() {
		transports.Wait()
		close(components.transportsDone)
	}()

	for _, module := range a.modules {
		if runner, ok := module.(Runner); ok {
			name := module.Name()
			components.moduleDone[name] = components.startRunner(ctx, fmt.Sprintf("module runner %q", name), func() error {
				return a.call("module", string(name), "Run", func() error { return runner.Run(ctx) })
			})
		}
	}
	for _, service := range a.applicationServices {
		if runner, ok := service.Service.(Runner); ok {
			name := service.Name()
			components.serviceDone[name] = components.startRunner(ctx, fmt.Sprintf("application service runner %q", name), func() error {
				return a.call("service", name, "Run", func() error { return runner.Run(ctx) })
			})
		}
	}
	return components
}

func (g *componentGroup) startRunner(ctx context.Context, name string, run func() error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.recordEnd(ctx, name, run())
	}()
	return done
}

// recordEnd records a component that returned from Run. That's a failure,
// unless the application is stopping.
func (g *componentGroup) recordEnd(ctx context.Context, name string, err error) {
	if ctx.Err() != nil && (err == nil || cancellationError(ctx, err)) {
		return
	}
	if err == nil {
		err = errors.New("stopped unexpectedly")
	}
	err = fmt.Errorf("fw: %s: %w", name, err)
	g.mu.Lock()
	g.failureErrors = append(g.failureErrors, err)
	g.mu.Unlock()
	g.failures <- err
}

func (g *componentGroup) failureError() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return errors.Join(g.failureErrors...)
}

func (a *App) stopTransports(ctx context.Context, transports []Transport) error {
	errs := make([]error, len(transports))
	var stops sync.WaitGroup
	for i, transport := range transports {
		stops.Go(func() {
			name := transport.Name()
			a.logger.Info("stopping transport", "transport", name)
			if err := a.call("transport", name, "Stop", func() error { return transport.Stop(ctx) }); err != nil {
				errs[i] = fmt.Errorf("fw: stop transport %q: %w", name, err)
			}
		})
	}
	stops.Wait()
	return errors.Join(errs...)
}
