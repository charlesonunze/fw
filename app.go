package fw

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

const defaultFinalizationTimeout = 5 * time.Second

// App is the application container that manages modules, services, optional
// transports, and their shared lifecycle.
type App struct {
	modules             []Module
	registeredModules   []Module
	initializedModules  []Module
	preRegistered       []Service
	serviceDependencies map[string][]reflect.Type
	optionalReadiness   map[string]struct{}
	transports          []Transport
	health              *healthEvaluator
	logger              *slog.Logger
	services            *ServiceRegistry
	moduleScopes        map[ModuleName]*ServiceRegistry
	shutdownTimeout     time.Duration
	finalizationTimeout time.Duration

	lifecycleMu   sync.Mutex
	state         appState
	stopRequested bool
	stopContext   context.Context
	stopCh        chan struct{}
	stopped       chan struct{}
	runtimeCancel context.CancelCauseFunc
	shutdownErr   error
	closeOnce     sync.Once
	closeErr      error
	finalizeOnce  sync.Once
	finalizeErr   error
	ready         atomic.Bool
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
	shutdownTimeout := config.ShutdownTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = defaultShutdownTimeout
	}
	finalizationTimeout := config.FinalizationTimeout
	if finalizationTimeout == 0 {
		finalizationTimeout = defaultFinalizationTimeout
	}

	a := &App{
		transports:          append([]Transport(nil), config.Transports...),
		health:              newHealthEvaluator(),
		logger:              config.Logger,
		services:            NewServiceRegistry(),
		shutdownTimeout:     shutdownTimeout,
		finalizationTimeout: finalizationTimeout,
		state:               appStateNew,
		stopCh:              make(chan struct{}),
		stopped:             make(chan struct{}),
	}
	// Unit-level health evaluation remains useful before a transport is started.
	// Start marks the app unavailable until startup completes.
	a.ready.Store(true)
	return a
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
	if a.services == nil {
		a.services = NewServiceRegistry()
	}
	registration, err := a.services.registerApplication(svc, options...)
	if err != nil {
		return fmt.Errorf("fw: register application service: %w", err)
	}
	a.preRegistered = append(a.preRegistered, svc)
	if len(registration.dependencies) > 0 {
		if a.serviceDependencies == nil {
			a.serviceDependencies = make(map[string][]reflect.Type)
		}
		a.serviceDependencies[svc.Name()] = append(
			[]reflect.Type(nil),
			registration.dependencies...,
		)
	}
	if registration.optionalReadiness {
		if a.optionalReadiness == nil {
			a.optionalReadiness = make(map[string]struct{})
		}
		a.optionalReadiness[svc.Name()] = struct{}{}
	}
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

func (a *App) ensureLogger() {
	if a.logger == nil {
		a.logger = newDefaultLogger()
	}
}

// setup initialises shared state before modules are wired.
func (a *App) setup() error {
	if a.services == nil {
		a.services = NewServiceRegistry()
	}
	if a.shutdownTimeout < 0 {
		return fmt.Errorf("fw: shutdown timeout cannot be negative")
	}
	if a.finalizationTimeout < 0 {
		return fmt.Errorf("fw: finalization timeout cannot be negative")
	}
	orderedServices, err := orderApplicationServices(
		a.preRegistered,
		a.serviceDependencies,
		a.services,
	)
	if err != nil {
		return err
	}
	a.preRegistered = orderedServices
	a.registeredModules = nil
	a.initializedModules = nil
	ordered, imports, err := orderModules(a.modules)
	if err != nil {
		return err
	}
	a.modules = ordered
	a.moduleScopes = make(map[ModuleName]*ServiceRegistry, len(ordered))
	for _, module := range ordered {
		name := module.Name()
		a.moduleScopes[name] = a.services.forModule(name, imports[name])
	}
	for i, transport := range a.transports {
		if isNilTransport(transport) {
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
			return fmt.Errorf("fw: failed to register module %q: %w", name, err)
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
			return fmt.Errorf("fw: failed to initialize module %q: %w", name, err)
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

func (a *App) closeResources() error {
	a.closeOnce.Do(func() {
		var closeErrors []error
		for i := len(a.registeredModules) - 1; i >= 0; i-- {
			if err := a.closeModule(a.registeredModules[i]); err != nil {
				closeErrors = append(closeErrors, err)
			}
		}

		for i := len(a.preRegistered) - 1; i >= 0; i-- {
			svc := a.preRegistered[i]
			if _, ok := svc.(Finalizer); ok {
				continue
			}
			name := svc.Name()
			a.logger.Info("closing service", "service", name)
			if err := a.call("service", name, "Close", svc.Close); err != nil {
				closeErrors = append(closeErrors, fmt.Errorf("fw: close application service %q: %w", name, err))
			}
		}

		a.closeErr = errors.Join(closeErrors...)
		a.logger.Info("shutdown complete")
	})
	return a.closeErr
}

func (a *App) finalizeApplicationServices(ctx context.Context) error {
	a.finalizeOnce.Do(func() {
		var finalizeErrors []error
		for i := len(a.preRegistered) - 1; i >= 0; i-- {
			svc := a.preRegistered[i]
			finalizer, ok := svc.(Finalizer)
			if !ok {
				continue
			}

			name := svc.Name()
			if err := a.call("service", name, "Finalize", func() error { return finalizer.Finalize(ctx) }); err != nil {
				finalizeErrors = append(finalizeErrors, fmt.Errorf(
					"fw: finalize application service %q: %w",
					name,
					err,
				))
			}
			if err := a.call("service", name, "Close", svc.Close); err != nil {
				finalizeErrors = append(finalizeErrors, fmt.Errorf(
					"fw: close application service %q: %w",
					name,
					err,
				))
			}
		}
		a.finalizeErr = errors.Join(finalizeErrors...)
	})
	return a.finalizeErr
}

func (a *App) closeModule(mod Module) error {
	name := mod.Name()
	a.logger.Info("closing module", "module", name)
	if err := a.call("module", string(name), "Close", mod.Close); err != nil {
		return fmt.Errorf("fw: close module %q: %w", name, err)
	}
	return nil
}
