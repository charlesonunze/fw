package fw

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeService implements each of these interfaces, for As and DependsOn.

type graphDatabase interface {
	Service
	graphDatabase()
}

type graphStore interface {
	Service
	graphStore()
}

type graphCache interface {
	Service
	graphCache()
}

type graphBroker interface {
	Service
	graphBroker()
}

type graphJobs interface {
	Service
	graphJobs()
}

func (*fakeService) graphDatabase() {}
func (*fakeService) graphStore()    {}
func (*fakeService) graphCache()    {}
func (*fakeService) graphBroker()   {}
func (*fakeService) graphJobs()     {}

func TestOrderApplicationServices(t *testing.T) {
	tests := []struct {
		name     string
		register func(t *testing.T, app *App)
		want     []string
	}{
		{
			name:     "no services",
			register: func(t *testing.T, app *App) {},
			want:     []string{},
		},
		{
			name: "one service",
			register: func(t *testing.T, app *App) {
				registerService(t, app, &fakeService{name: "postgres"})
			},
			want: []string{"postgres"},
		},
		{
			name: "independent services preserve registration order",
			register: func(t *testing.T, app *App) {
				registerService(t, app, &fakeService{name: "redis"})
				registerService(t, app, &fakeService{name: "postgres"})
			},
			want: []string{"redis", "postgres"},
		},
		{
			name: "multiple dependencies precede dependent",
			register: func(t *testing.T, app *App) {
				registerService(t, app, &fakeService{name: "reminders"},
					DependsOn[graphDatabase](),
					DependsOn[graphCache](),
					DependsOn[graphBroker](),
				)
				registerService(t, app, &fakeService{name: "redis"}, As[graphCache]())
				registerService(t, app, &fakeService{name: "postgres"}, As[graphDatabase]())
				registerService(t, app, &fakeService{name: "rabbitmq"}, As[graphBroker]())
			},
			want: []string{"redis", "postgres", "rabbitmq", "reminders"},
		},
		{
			name: "only the dependency changes places",
			register: func(t *testing.T, app *App) {
				registerService(t, app, &fakeService{name: "river"}, DependsOn[graphDatabase]())
				registerService(t, app, &fakeService{name: "metrics"})
				registerService(t, app, &fakeService{name: "postgres"}, As[graphDatabase]())
				registerService(t, app, &fakeService{name: "audit"})
			},
			want: []string{"postgres", "river", "metrics", "audit"},
		},
		{
			name: "transitive dependencies are ordered",
			register: func(t *testing.T, app *App) {
				registerService(t, app, &fakeService{name: "scheduler"}, DependsOn[graphJobs]())
				registerService(t, app, &fakeService{name: "river"},
					As[graphJobs](),
					DependsOn[graphDatabase](),
				)
				registerService(t, app, &fakeService{name: "postgres"}, As[graphDatabase]())
				registerService(t, app, &fakeService{name: "metrics"})
			},
			want: []string{"postgres", "river", "scheduler", "metrics"},
		},
		{
			name: "diamond dependency visits shared service once",
			register: func(t *testing.T, app *App) {
				registerService(t, app, &fakeService{name: "notification"},
					DependsOn[graphCache](),
					DependsOn[graphJobs](),
				)
				registerService(t, app, &fakeService{name: "redis"},
					As[graphCache](),
					DependsOn[graphDatabase](),
				)
				registerService(t, app, &fakeService{name: "river"},
					As[graphJobs](),
					DependsOn[graphDatabase](),
				)
				registerService(t, app, &fakeService{name: "postgres"}, As[graphDatabase]())
			},
			want: []string{"postgres", "redis", "river", "notification"},
		},
		{
			name: "different contracts for one dependency collapse to one edge",
			register: func(t *testing.T, app *App) {
				registerService(t, app, &fakeService{name: "consumer"},
					DependsOn[graphDatabase](),
					DependsOn[graphStore](),
				)
				registerService(t, app, &fakeService{name: "postgres"},
					As[graphDatabase](),
					As[graphStore](),
				)
			},
			want: []string{"postgres", "consumer"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := New(Config{Logger: discardLogger()})
			test.register(t, app)
			if err := app.setup(); err != nil {
				t.Fatalf("setup() error = %v", err)
			}
			got := serviceNames(app.applicationServices)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("service order = %v, want %v", got, test.want)
			}
		})
	}
}

func TestOrderApplicationServicesRandomDAGs(t *testing.T) {
	rng := rand.New(rand.NewPCG(314, 159))
	for iteration := range 2000 {
		n := 1 + rng.IntN(80)
		edges := make([][]int, n)
		for i := range edges {
			for j := 0; j < i; j++ {
				if rng.IntN(10) == 0 {
					edges[i] = append(edges[i], j)
				}
			}
		}
		fixture := newServiceOrderingFixture(edges, rng.Perm(n))
		got, err := orderApplicationServices(fixture.services, fixture.registry)
		if err != nil {
			t.Fatalf("graph %d: orderApplicationServices() error = %v", iteration, err)
		}
		if err := fixture.checkOrder(got); err != nil {
			t.Fatalf("graph %d: %v", iteration, err)
		}
	}
}

func TestApplicationServiceDependencyValidation(t *testing.T) {
	t.Run("missing dependency", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		registerService(t, app, &fakeService{name: "river"}, DependsOn[graphDatabase]())

		err := app.setup()
		if err == nil || !strings.Contains(err.Error(), `service "river" depends on unregistered provider type`) {
			t.Fatalf("setup() error = %v, want missing dependency error", err)
		}
	})

	t.Run("self dependency", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		registerService(t, app, &fakeService{name: "postgres"},
			As[graphDatabase](),
			DependsOn[graphDatabase](),
		)

		err := app.setup()
		if err == nil || !strings.Contains(err.Error(), `service "postgres" depends on itself`) {
			t.Fatalf("setup() error = %v, want self dependency error", err)
		}
	})

	t.Run("finalizer cannot depend on non-finalizer", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "observability"}},
			DependsOn[graphDatabase](),
		)
		registerService(t, app, &fakeService{name: "postgres"}, As[graphDatabase]())

		err := app.setup()
		if err == nil || !strings.Contains(err.Error(), `finalizer application service "observability" depends on non-finalizer service "postgres"`) {
			t.Fatalf("setup() error = %v, want unsafe finalizer dependency error", err)
		}
	})

	t.Run("finalizer can depend on finalizer", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "audit"}},
			DependsOn[graphDatabase](),
		)
		registerService(t, app, &fakeFinalizer{fakeService: fakeService{name: "observability"}},
			As[graphDatabase](),
		)

		if err := app.setup(); err != nil {
			t.Fatalf("setup() error = %v", err)
		}
		want := []string{"observability", "audit"}
		if got := serviceNames(app.applicationServices); !reflect.DeepEqual(got, want) {
			t.Fatalf("service order = %v, want %v", got, want)
		}
	})

	t.Run("two service cycle", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		registerService(t, app, &fakeService{name: "river"},
			As[graphJobs](),
			DependsOn[graphDatabase](),
		)
		registerService(t, app, &fakeService{name: "postgres"},
			As[graphDatabase](),
			DependsOn[graphJobs](),
		)

		err := app.setup()
		if err == nil || !strings.Contains(err.Error(), "river -> postgres -> river") {
			t.Fatalf("setup() error = %v, want complete cycle", err)
		}
	})

	t.Run("long cycle", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		registerService(t, app, &fakeService{name: "scheduler"},
			As[graphBroker](),
			DependsOn[graphJobs](),
		)
		registerService(t, app, &fakeService{name: "river"},
			As[graphJobs](),
			DependsOn[graphDatabase](),
		)
		registerService(t, app, &fakeService{name: "postgres"},
			As[graphDatabase](),
			DependsOn[graphBroker](),
		)

		err := app.setup()
		if err == nil || !strings.Contains(err.Error(), "scheduler -> river -> postgres -> scheduler") {
			t.Fatalf("setup() error = %v, want complete cycle", err)
		}
	})
}

func TestDependsOnOptionValidation(t *testing.T) {
	t.Run("requires interface", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		err := app.RegisterService(&fakeService{name: "river"}, DependsOn[*fakeService]())
		if err == nil || !strings.Contains(err.Error(), "requires an interface type") {
			t.Fatalf("RegisterService() error = %v, want interface error", err)
		}
	})

	t.Run("rejects duplicate dependency type", func(t *testing.T) {
		app := New(Config{Logger: discardLogger()})
		err := app.RegisterService(
			&fakeService{name: "river"},
			DependsOn[graphDatabase](),
			DependsOn[graphDatabase](),
		)
		if err == nil || !strings.Contains(err.Error(), "declared more than once") {
			t.Fatalf("RegisterService() error = %v, want duplicate dependency error", err)
		}
	})

	t.Run("rejects registry usage", func(t *testing.T) {
		registry := NewServiceRegistry()
		err := registry.Register(&fakeService{name: "river"}, DependsOn[graphDatabase]())
		if err == nil || !strings.Contains(err.Error(), "only valid with App.RegisterService") {
			t.Fatalf("Register() error = %v, want application service error", err)
		}
	})
}

func TestApplicationServiceDependenciesControlShutdownOrder(t *testing.T) {
	recorder := &eventRecorder{}
	dependentStarted := make(chan struct{})
	databaseStarted := make(chan struct{})
	dependent := &fakeService{name: "river", recorder: recorder, run: signalRun(dependentStarted)}
	database := &fakeService{name: "postgres", recorder: recorder, run: signalRun(databaseStarted)}

	app := New(Config{Logger: discardLogger()})
	registerService(t, app, dependent, DependsOn[graphDatabase]())
	registerService(t, app, database, As[graphDatabase]())

	startDone := make(chan error, 1)
	go func() { startDone <- app.Start(context.Background()) }()
	waitForSignal(t, dependentStarted, "dependent service runner")
	waitForSignal(t, databaseStarted, "database service runner")

	stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.Stop(stopCtx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-startDone; err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	events := recorder.snapshot()
	assertBefore(t, events, "stop service river", "stop service postgres")
	assertBefore(t, events, "close service river", "close service postgres")
}

func TestApplicationServiceFinalizersRespectDependencyOrder(t *testing.T) {
	recorder := &eventRecorder{}
	dependent := &fakeFinalizer{fakeService: fakeService{name: "audit", recorder: recorder}}
	dependency := &fakeFinalizer{fakeService: fakeService{name: "observability", recorder: recorder}}
	app := New(Config{Logger: discardLogger()})
	registerService(t, app, dependent, DependsOn[graphDatabase]())
	registerService(t, app, dependency, As[graphDatabase]())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	events := recorder.snapshot()
	assertBefore(t, events, "finalize service audit", "close service audit")
	assertBefore(t, events, "close service audit", "finalize service observability")
	assertBefore(t, events, "finalize service observability", "close service observability")
}

func TestApplicationServiceDependencyFailureStillClosesServices(t *testing.T) {
	recorder := &eventRecorder{}
	app := New(Config{Logger: discardLogger()})
	registerService(t, app, &fakeService{name: "river", recorder: recorder}, DependsOn[graphDatabase]())

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "unregistered provider type") {
		t.Fatalf("Start() error = %v, want dependency error", err)
	}
	assertContains(t, recorder.snapshot(), "close service river")
}

func TestApplicationServiceDependenciesControlCloseOrderOnStartupFailure(t *testing.T) {
	recorder := &eventRecorder{}
	dependent := &fakeService{name: "river", recorder: recorder}
	database := &fakeService{name: "postgres", recorder: recorder}
	var transport *fakeTransport

	app := New(Config{
		Logger:     discardLogger(),
		Transports: []Transport{transport},
	})
	registerService(t, app, dependent, DependsOn[graphDatabase]())
	registerService(t, app, database, As[graphDatabase]())

	err := app.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "transport 0 is nil") {
		t.Fatalf("Start() error = %v, want nil transport error", err)
	}
	assertBefore(t, recorder.snapshot(), "close service river", "close service postgres")
}

func TestApplicationServiceDependenciesControlCloseOrderForCancelledStart(t *testing.T) {
	recorder := &eventRecorder{}
	dependent := &fakeService{name: "river", recorder: recorder}
	database := &fakeService{name: "postgres", recorder: recorder}

	app := New(Config{Logger: discardLogger()})
	registerService(t, app, dependent, DependsOn[graphDatabase]())
	registerService(t, app, database, As[graphDatabase]())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	assertBefore(t, recorder.snapshot(), "close service river", "close service postgres")
}

func TestApplicationServiceDependencyCloseErrorsAreAggregated(t *testing.T) {
	dependentCloseErr := errors.New("river close failed")
	databaseCloseErr := errors.New("postgres close failed")
	app := New(Config{Logger: discardLogger()})
	registerService(t, app, &fakeService{name: "river", close: func() error { return dependentCloseErr }}, DependsOn[graphDatabase]())
	registerService(t, app, &fakeService{name: "postgres", close: func() error { return databaseCloseErr }}, As[graphDatabase]())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := app.Start(ctx)
	for _, want := range []error{dependentCloseErr, databaseCloseErr} {
		if !errors.Is(err, want) {
			t.Errorf("Start() error = %v, missing %v", err, want)
		}
	}
}

func registerService(
	t *testing.T,
	app *App,
	service Service,
	options ...RegistrationOption,
) {
	t.Helper()
	if err := app.RegisterService(service, options...); err != nil {
		t.Fatalf("RegisterService(%q) error = %v", service.Name(), err)
	}
}

func serviceNames(services []applicationService) []string {
	names := make([]string, len(services))
	for index, service := range services {
		names[index] = service.Name()
	}
	return names
}
