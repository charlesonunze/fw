package fw

import (
	"context"
	"reflect"
)

// Service is the interface that all registered services must implement.
// Name is the unique operational identity used for diagnostics and lifecycle
// logging. Dependency lookup uses exact Go types instead. Health contributes to
// application readiness by default and must honor context cancellation. An
// application service can opt out of readiness with OptionalReadiness.
type Service interface {
	Name() string
	Health(ctx context.Context) error
	Close() error
}

// applicationService is a service registered with App.RegisterService.
type applicationService struct {
	Service
	dependencies []reflect.Type // the interfaces given to DependsOn
	optional     bool           // it doesn't affect readiness
}

// finalizes reports whether the service is a Finalizer, which closes last.
func (s applicationService) finalizes() bool {
	_, ok := s.Service.(Finalizer)
	return ok
}
