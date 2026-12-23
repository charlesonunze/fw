package fw

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

type registryPublisher interface {
	Publish() string
}

func (*fakeService) Publish() string { return "published" }

type registryReader interface {
	Read() string
}

func TestServiceRegistryRegisterReturnsErrors(t *testing.T) {
	tests := []struct {
		name    string
		service Service
		want    string
	}{
		{name: "nil interface", want: "nil service"},
		{name: "typed nil", service: (*fakeService)(nil), want: "nil service"},
		{name: "empty name", service: &fakeService{}, want: "name cannot be empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := NewServiceRegistry()
			err := registry.Register(tt.service)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Register() error = %v, want error containing %q", err, tt.want)
			}
		})
	}

	registry := NewServiceRegistry()
	first := &fakeService{name: "postgres"}
	if err := registry.Register(first); err != nil {
		t.Fatalf("first Register() error = %v", err)
	}
	err := registry.Register(&fakeService{name: "postgres"})
	if err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("duplicate Register() error = %v, want duplicate error", err)
	}
	got, getErr := GetService[*fakeService](registry)
	if getErr != nil || got != first {
		t.Fatalf("GetService() = %p, %v; want original %p", got, getErr, first)
	}
}

func TestServiceRegistryResolvesConcreteTypeWithoutCallingNameOnNil(t *testing.T) {
	registry := NewServiceRegistry()
	want := &fakeService{name: "rabbitmq"}
	if err := registry.Register(want); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	got, err := GetService[*fakeService](registry)
	if err != nil {
		t.Fatalf("GetService() error = %v", err)
	}
	if got != want {
		t.Fatalf("GetService() = %p, want %p", got, want)
	}
}

func TestServiceRegistryExposesInterface(t *testing.T) {
	registry := NewServiceRegistry()
	want := &fakeService{name: "rabbitmq"}
	if err := registry.Register(want, As[registryPublisher]()); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	got, err := GetService[registryPublisher](registry)
	if err != nil {
		t.Fatalf("GetService() error = %v", err)
	}
	if got != want || got.Publish() != "published" {
		t.Fatalf("GetService() = %#v, want registered publisher", got)
	}
}

func TestServiceRegistryRejectsInvalidOptions(t *testing.T) {
	tests := []struct {
		name    string
		options []RegistrationOption
		wantErr string
	}{
		{name: "concrete type", options: []RegistrationOption{As[*fakeService]()}, wantErr: "requires an interface"},
		{name: "unimplemented interface", options: []RegistrationOption{As[registryReader]()}, wantErr: "does not implement"},
		{
			name:    "interface given twice",
			options: []RegistrationOption{As[registryPublisher](), As[registryPublisher]()},
			wantErr: "exposed more than once",
		},
		{name: "nil", options: []RegistrationOption{nil}, wantErr: "option cannot be nil"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := NewServiceRegistry()
			err := registry.Register(&fakeService{name: "rabbitmq"}, tt.options...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Register() error = %v, want error containing %q", err, tt.wantErr)
			}
			if _, getErr := GetService[*fakeService](registry); getErr == nil {
				t.Fatal("failed registration exposed the service")
			}
		})
	}
}

func TestServiceRegistryRejectsDuplicateInterfaceProvider(t *testing.T) {
	registry := NewServiceRegistry()
	if err := registry.Register(&fakeService{name: "rabbitmq"}, As[registryPublisher]()); err != nil {
		t.Fatalf("first Register() error = %v", err)
	}

	type otherService struct{ fakeService }
	err := registry.Register(&otherService{fakeService{name: "nats"}}, As[registryPublisher]())
	if err == nil || !strings.Contains(err.Error(), "already exposed") {
		t.Fatalf("duplicate provider Register() error = %v, want duplicate error", err)
	}
	if _, getErr := GetService[*otherService](registry); getErr == nil {
		t.Fatal("failed provider registration exposed the service")
	}
}

func TestServiceRegistryReportsAmbiguousConcreteType(t *testing.T) {
	registry := NewServiceRegistry()
	if err := registry.Register(&fakeService{name: "primary"}); err != nil {
		t.Fatalf("primary Register() error = %v", err)
	}
	if err := registry.Register(&fakeService{name: "replica"}); err != nil {
		t.Fatalf("replica Register() error = %v", err)
	}

	_, err := GetService[*fakeService](registry)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("GetService() error = %v, want ambiguity error", err)
	}
}

func TestServiceRegistryZeroValue(t *testing.T) {
	var registry ServiceRegistry
	want := &fakeService{name: "rabbitmq"}
	if err := registry.Register(want, As[registryPublisher]()); err != nil {
		t.Fatal(err)
	}
	got, err := GetService[*fakeService](&registry)
	if err != nil || got != want {
		t.Fatalf("GetService() = %v, %v; want %v", got, err, want)
	}
	gotInterface, err := GetService[registryPublisher](registry.forModule("user", nil))
	if err != nil || gotInterface != want {
		t.Fatalf("scoped GetService() = %v, %v; want %v", gotInterface, err, want)
	}
}

func TestGetServiceMissingRegistryOrType(t *testing.T) {
	tests := []struct {
		name     string
		registry *ServiceRegistry
		wantErr  string
	}{
		{name: "nil registry", wantErr: "registry is nil"},
		{name: "zero value", registry: &ServiceRegistry{}, wantErr: "is not registered"},
		{name: "empty registry", registry: NewServiceRegistry(), wantErr: "is not registered"},
		{name: "empty scope", registry: NewServiceRegistry().forModule("user", nil), wantErr: "is not registered"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetService[*fakeService](tt.registry)
			if got != nil || err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("GetService() = %v, %v; want nil and %q", got, err, tt.wantErr)
			}
		})
	}
}

func TestMustGetServicePanicsWithoutTheService(t *testing.T) {
	registry := NewServiceRegistry()
	want := &fakeService{name: "rabbitmq"}
	if err := registry.Register(want); err != nil {
		t.Fatal(err)
	}
	if got := MustGetService[*fakeService](registry); got != want {
		t.Fatalf("MustGetService() = %v, want %v", got, want)
	}
	defer func() {
		if recovered := recover(); !strings.Contains(fmt.Sprint(recovered), "is not registered") {
			t.Fatalf("MustGetService() panicked with %v, want the missing service", recovered)
		}
	}()
	MustGetService[registryPublisher](registry)
}

func TestGetServiceFiltersConcreteProviders(t *testing.T) {
	registry := NewServiceRegistry()
	services := []*fakeService{
		{name: "hidden_first"}, {name: "user"}, {name: "auth"}, {name: "hidden_last"},
	}
	for _, service := range services {
		if err := registry.forModule(ModuleName(service.name), nil).Register(service); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name     string
		registry *ServiceRegistry
		want     *fakeService
		wantErr  string
	}{
		{name: "owner", registry: registry.forModule("user", nil), want: services[1]},
		{name: "direct import", registry: registry.forModule("todo", []ModuleName{"user"}), want: services[1]},
		{name: "last provider", registry: registry.forModule("todo", []ModuleName{"hidden_last"}), want: services[3]},
		{name: "no import", registry: registry.forModule("todo", nil), wantErr: "cannot access provider type"},
		{
			name:     "multiple imports",
			registry: registry.forModule("todo", []ModuleName{"auth", "user"}),
			wantErr:  "ambiguous across services user, auth;",
		},
		{
			name:     "owner and import",
			registry: registry.forModule("user", []ModuleName{"auth"}),
			wantErr:  "ambiguous across services user, auth;",
		},
		{
			name:     "unscoped",
			registry: registry,
			wantErr:  "ambiguous across services hidden_first, user, auth, hidden_last;",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetService[*fakeService](tt.registry)
			if got != tt.want {
				t.Fatalf("GetService() = %v, want %v", got, tt.want)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("GetService() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestServiceRegistryConcurrentRegistrationAndLookup(t *testing.T) {
	var registry ServiceRegistry
	var workers sync.WaitGroup
	start := make(chan struct{})
	for i := range 16 {
		workers.Go(func() {
			<-start
			want := &fakeService{name: fmt.Sprintf("service%d", i)}
			scope := registry.forModule(ModuleName(want.name), nil)
			if err := scope.Register(want); err != nil {
				t.Error(err)
				return
			}
			for range 100 {
				got, err := GetService[*fakeService](scope)
				if err != nil || got != want {
					t.Errorf("GetService() = %v, %v; want %v", got, err, want)
					return
				}
			}
		})
	}
	close(start)
	workers.Wait()
}

func TestAppRegisterServiceReturnsErrorsImmediately(t *testing.T) {
	recorder := &eventRecorder{}
	app := New(Config{Logger: discardLogger()})
	first := &fakeService{name: "postgres", recorder: recorder}
	if err := app.RegisterService(first, As[registryPublisher]()); err != nil {
		t.Fatalf("first RegisterService() error = %v", err)
	}
	got, getErr := GetService[*fakeService](app.services)
	if getErr != nil || got != first {
		t.Fatalf("immediately registered service = %p, %v; want %p", got, getErr, first)
	}

	err := app.RegisterService(&fakeService{name: "postgres", recorder: recorder})
	if err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("duplicate RegisterService() error = %v, want duplicate error", err)
	}
	if len(app.applicationServices) != 1 {
		t.Fatalf("owned application services = %d, want 1", len(app.applicationServices))
	}
	publisher, err := GetService[registryPublisher](app.services)
	if err != nil || publisher != first {
		t.Fatalf("GetService[registryPublisher]() = %#v, %v; want registered service", publisher, err)
	}

	app.closeResources()
	if events := recorder.snapshot(); len(events) != 1 {
		t.Fatalf("closing the resources did %v, want only the accepted service closed", events)
	}
}

func TestOptionalReadinessOptionValidation(t *testing.T) {
	t.Run("rejects registry usage", func(t *testing.T) {
		registry := NewServiceRegistry()
		err := registry.Register(&fakeService{name: "cache"}, OptionalReadiness())
		if err == nil || !strings.Contains(err.Error(), "only valid with App.RegisterService") {
			t.Fatalf("Register() error = %v, want application service error", err)
		}
	})

	t.Run("rejects duplicate configuration", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		err := app.RegisterService(
			&fakeService{name: "cache"},
			OptionalReadiness(),
			OptionalReadiness(),
		)
		if err == nil || !strings.Contains(err.Error(), "configured more than once") {
			t.Fatalf("RegisterService() error = %v, want duplicate readiness error", err)
		}
		if len(app.applicationServices) != 0 {
			t.Fatalf("owned application services = %d, want 0", len(app.applicationServices))
		}
	})

	t.Run("records application service metadata", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		service := &fakeService{name: "cache"}
		registerService(t, app, service, OptionalReadiness())
		if !app.applicationServices[0].optional {
			t.Fatal("optional readiness metadata was not recorded")
		}
	})
}
