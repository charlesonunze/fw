package fw

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const defaultFinalizationTimeout = 5 * time.Second

// App is the application container that manages modules, services, optional
// transports, and their shared lifecycle.
type App struct {
	modules             []Module
	registeredModules   []Module
	initializedModules  []Module
	applicationServices []applicationService
	transports          []Transport
	health              *healthEvaluator
	logger              *slog.Logger
	services            *ServiceRegistry
	moduleScopes        map[ModuleName]*ServiceRegistry
	shutdownTimeout     time.Duration
	finalizationTimeout time.Duration

	lifecycleMu   sync.Mutex
	state         appState
	runtimeCancel context.CancelCauseFunc
	stopContext   context.Context // the first Stop call's, set before stopCh is closed
	stopCh        chan struct{}   // closed by the first Stop call
	shutdownErr   error           // set before stopped is closed
	stopped       chan struct{}   // closed once shutdown has ended
}

// Config configures an App. Logger defaults to JSON on stdout at info level,
// and an empty Transports slice creates a worker-only application.
type Config struct {
	Logger     *slog.Logger
	Transports []Transport
	// ShutdownTimeout bounds cooperative shutdown. Zero defaults to 30 seconds.
	ShutdownTimeout time.Duration
	// FinalizationTimeout caps the shared Finalizer phase. Zero defaults to five
	// seconds. When finalizers exist, up to half the remaining shutdown budget
	// is reserved for them, without extending the overall deadline.
	FinalizationTimeout time.Duration
}

// New creates an App from config.
func New(config Config) *App {
	logger := cmp.Or(config.Logger, newDefaultLogger())
	return &App{
		transports:          slices.Clone(config.Transports),
		health:              newHealthEvaluator(logger),
		logger:              logger,
		services:            NewServiceRegistry(),
		shutdownTimeout:     cmp.Or(config.ShutdownTimeout, defaultShutdownTimeout),
		finalizationTimeout: cmp.Or(config.FinalizationTimeout, defaultFinalizationTimeout),
		state:               appStateNew,
		stopCh:              make(chan struct{}),
		stopped:             make(chan struct{}),
	}
}

// RegisterService registers an application-wide service such as a database,
// broker, or cache before module registration. Registered services contribute
// to readiness by default and are shut down gracefully on exit. Use As to
// expose additional interface contracts, DependsOn to declare lifecycle
// dependencies, and OptionalReadiness for a non-critical dependency whose
// health must remain visible. Call RegisterService before Start: afterwards it
// returns an error, because the service would never be started, health
// checked or closed. It is safe for concurrent use.
func (a *App) RegisterService(svc Service, options ...RegistrationOption) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.state != appStateNew {
		return fmt.Errorf("fw: register application service: application is %s; register services before Start", a.state)
	}
	registration, err := a.services.registerApplication(svc, options...)
	if err != nil {
		return fmt.Errorf("fw: register application service: %w", err)
	}
	a.applicationServices = append(a.applicationServices, applicationService{
		Service:      svc,
		dependencies: registration.dependencies,
		optional:     registration.optionalReadiness,
	})
	return nil
}

// RegisterModules adds modules to the app. Argument order does not control
// lifecycle order; fw derives that from each module's Imports declaration.
// Call RegisterModules before Start: afterwards it returns an error, because
// the modules would never be started or closed. It is safe for concurrent use.
func (a *App) RegisterModules(modules ...Module) error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if a.state != appStateNew {
		return fmt.Errorf("fw: register modules: application is %s; register modules before Start", a.state)
	}
	a.modules = append(a.modules, modules...)
	return nil
}

// setup checks the configuration, and puts the services and modules in the
// order of their dependencies.
func (a *App) setup() error {
	if a.shutdownTimeout < 0 {
		return errors.New("fw: shutdown timeout cannot be negative")
	}
	if a.finalizationTimeout < 0 {
		return errors.New("fw: finalization timeout cannot be negative")
	}
	services, err := orderApplicationServices(a.applicationServices, a.services)
	if err != nil {
		return fmt.Errorf("fw: %w", err)
	}
	a.applicationServices = services
	modules, imports, err := orderModules(a.modules)
	if err != nil {
		return fmt.Errorf("fw: %w", err)
	}
	a.modules = modules
	a.moduleScopes = make(map[ModuleName]*ServiceRegistry, len(modules))
	for _, module := range modules {
		name := module.Name()
		a.moduleScopes[name] = a.services.forModule(name, imports[name])
	}
	for i, transport := range a.transports {
		if isNil(transport) {
			return fmt.Errorf("fw: transport %d is nil", i)
		}
	}
	return nil
}

// registerModules calls Register in dependency order before initialization.
func (a *App) registerModules() error {
	for _, mod := range a.modules {
		name := mod.Name()
		a.logger.Info("registering module", "module", name)
		a.registeredModules = append(a.registeredModules, mod)
		deps := a.moduleDeps(mod)
		if err := a.call("module", string(name), "Register", func() error { return mod.Register(deps) }); err != nil {
			return fmt.Errorf("fw: register module %q: %w", name, err)
		}
	}
	return nil
}

// initModules calls Init after every module has registered its services.
func (a *App) initModules(ctx context.Context) error {
	for _, mod := range a.registeredModules {
		name := mod.Name()
		a.logger.Info("initializing module", "module", name)
		a.initializedModules = append(a.initializedModules, mod)
		deps := a.moduleDeps(mod)
		if err := a.call("module", string(name), "Init", func() error { return mod.Init(ctx, deps) }); err != nil {
			return fmt.Errorf("fw: initialize module %q: %w", name, err)
		}
	}
	return nil
}

func (a *App) moduleDeps(module Module) *Deps {
	return &Deps{
		Logger:   a.logger,
		Services: a.moduleScopes[module.Name()],
	}
}

// closeResources closes the modules, and then the application services that
// aren't Finalizers. Each one closes before those it depends on.
func (a *App) closeResources() error {
	var errs []error
	for _, mod := range slices.Backward(a.registeredModules) {
		name := mod.Name()
		a.logger.Info("closing module", "module", name)
		if err := a.call("module", string(name), "Close", mod.Close); err != nil {
			errs = append(errs, fmt.Errorf("fw: close module %q: %w", name, err))
		}
	}
	for _, svc := range slices.Backward(a.applicationServices) {
		if svc.finalizes() {
			continue
		}
		name := svc.Name()
		a.logger.Info("closing service", "service", name)
		if err := a.call("service", name, "Close", svc.Close); err != nil {
			errs = append(errs, fmt.Errorf("fw: close application service %q: %w", name, err))
		}
	}
	a.logger.Info("shutdown complete")
	return errors.Join(errs...)
}

// finalizeApplicationServices finalizes and closes each Finalizer. It logs
// nothing, because the logger may write to one of them.
func (a *App) finalizeApplicationServices(ctx context.Context) error {
	var errs []error
	for _, svc := range slices.Backward(a.applicationServices) {
		finalizer, ok := svc.Service.(Finalizer)
		if !ok {
			continue
		}
		name := svc.Name()
		if err := a.call("service", name, "Finalize", func() error { return finalizer.Finalize(ctx) }); err != nil {
			errs = append(errs, fmt.Errorf("fw: finalize application service %q: %w", name, err))
		}
		if err := a.call("service", name, "Close", svc.Close); err != nil {
			errs = append(errs, fmt.Errorf("fw: close application service %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}
