package fw

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// The modules below use each other's services through these interfaces.
// fakeService implements both.
type (
	phaseUserProvider interface{ User() }
	phaseAuthorizer   interface{ Authorize() }
)

func (*fakeService) User()      {}
func (*fakeService) Authorize() {}

func TestModuleRegistrationOrderDoesNotAffectDependencyResolution(t *testing.T) {
	recorder := &eventRecorder{}
	todo := &fakeModule{
		name:     "todo",
		imports:  []ModuleName{"auth"},
		recorder: recorder,
		register: func(deps *Deps) error {
			if _, err := GetService[phaseAuthorizer](deps.Services); err != nil {
				return err
			}
			return deps.Services.Register(&fakeService{name: "todo"})
		},
	}
	auth := &fakeModule{
		name:     "auth",
		imports:  []ModuleName{"user"},
		recorder: recorder,
		register: func(deps *Deps) error {
			if _, err := GetService[phaseUserProvider](deps.Services); err != nil {
				return err
			}
			return deps.Services.Register(&fakeService{name: "auth"}, As[phaseAuthorizer]())
		},
	}
	user := &fakeModule{
		name:     "user",
		recorder: recorder,
		register: func(deps *Deps) error {
			return deps.Services.Register(&fakeService{name: "user"}, As[phaseUserProvider]())
		},
	}

	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(todo, auth, user)
	if err := app.setup(); err != nil {
		t.Fatalf("setup() error = %v", err)
	}
	if err := app.registerModules(); err != nil {
		t.Fatalf("registerModules() error = %v", err)
	}
	if err := app.initModules(context.Background()); err != nil {
		t.Fatalf("initModules() error = %v", err)
	}

	want := []string{
		"register module user",
		"register module auth",
		"register module todo",
		"init module user",
		"init module auth",
		"init module todo",
	}
	if events := recorder.snapshot(); !slices.Equal(events, want) {
		t.Fatalf("lifecycle events = %v, want %v", events, want)
	}

	app.closeResources()
	want = append(want, "close module todo", "close module auth", "close module user")
	if events := recorder.snapshot(); !slices.Equal(events, want) {
		t.Fatalf("cleanup events = %v, want %v", events, want)
	}
}

func TestModuleCannotResolveTransitivelyImportedService(t *testing.T) {
	user := &fakeModule{
		name: "user",
		register: func(deps *Deps) error {
			return deps.Services.Register(&fakeService{name: "user"}, As[phaseUserProvider]())
		},
	}
	auth := &fakeModule{
		name:    "auth",
		imports: []ModuleName{"user"},
		register: func(deps *Deps) error {
			if _, err := GetService[phaseUserProvider](deps.Services); err != nil {
				return err
			}
			return deps.Services.Register(&fakeService{name: "auth"}, As[phaseAuthorizer]())
		},
	}
	todo := &fakeModule{
		name:    "todo",
		imports: []ModuleName{"auth"},
		register: func(deps *Deps) error {
			if _, err := GetService[phaseAuthorizer](deps.Services); err != nil {
				return err
			}
			_, err := GetService[phaseUserProvider](deps.Services)
			return err
		},
	}

	app := New(Config{Logger: discardLogger()})
	app.RegisterModules(todo, auth, user)
	if err := app.setup(); err != nil {
		t.Fatalf("setup() error = %v", err)
	}
	err := app.registerModules()
	if err == nil || !strings.Contains(err.Error(), `module "todo" cannot access provider type`) {
		t.Fatalf("registerModules() error = %v, want direct-import access error", err)
	}
}

func TestModuleScopeIncludesApplicationAndOwnedServices(t *testing.T) {
	type ownedService struct{ fakeService }
	database := &fakeService{name: "database"}
	userService := &ownedService{fakeService{name: "user"}}
	user := &fakeModule{
		name: "user",
		register: func(deps *Deps) error {
			resolved, err := GetService[*fakeService](deps.Services)
			if err != nil {
				return err
			}
			if resolved != database {
				t.Fatalf("application service = %p, want %p", resolved, database)
			}
			return deps.Services.Register(userService)
		},
		init: func(_ context.Context, deps *Deps) error {
			resolved, err := GetService[*ownedService](deps.Services)
			if err != nil {
				return err
			}
			if resolved != userService {
				t.Fatalf("owned service = %p, want %p", resolved, userService)
			}
			return nil
		},
	}

	app := New(Config{Logger: discardLogger()})
	registerService(t, app, database)
	app.RegisterModules(user)
	if err := app.setup(); err != nil {
		t.Fatalf("setup() error = %v", err)
	}
	if err := app.registerModules(); err != nil {
		t.Fatalf("registerModules() error = %v", err)
	}
	if err := app.initModules(context.Background()); err != nil {
		t.Fatalf("initModules() error = %v", err)
	}
}
