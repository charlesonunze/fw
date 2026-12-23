// Package chi connects native Chi HTTP modules to fw's HTTP transport.
//
// Usage:
//
//	import fwchi "github.com/charlesonunze/fw/adapters/chi"
//
//	r := chi.NewRouter()
//	httpTransport := fwhttp.New(fwchi.NewAdapter(r), fwhttp.Config{
//		Middleware: []fwhttp.Middleware{tracingMiddleware},
//	})
//	app := fw.New(fw.Config{Transports: []fw.Transport{httpTransport}})
//
// The adapter populates http.Request.Pattern with the matched Chi route
// template so outer standard HTTP middleware can use low-cardinality route
// names and metric attributes.
package chi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/charlesonunze/fw"
	fwhttp "github.com/charlesonunze/fw/transport/http"
	chi "github.com/go-chi/chi/v5"
)

// Module exposes native Chi routes with standard HTTP handlers and middleware.
type Module interface {
	RegisterRoutes(chi.Router)
}

// Adapter registers module routes on a caller-configured Chi router.
type Adapter struct {
	router chi.Router
}

// NewAdapter connects router to an fw HTTP transport.
func NewAdapter(router chi.Router) *Adapter {
	return &Adapter{router: router}
}

func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if routeContext := chi.RouteContext(r.Context()); routeContext != nil {
		a.router.ServeHTTP(w, r)
		if pattern := routeContext.RoutePattern(); pattern != "" {
			r.Pattern = pattern
		}
		return
	}

	// Chi normally stores its route context on a request copy. Owning that
	// context here lets the adapter propagate the final pattern to the caller.
	// Each request gets a new one, so a goroutine that outlives its request
	// can still read the URL parameters.
	routeContext := chi.NewRouteContext()
	routeContext.Routes = a.router
	defer a.setPattern(r, routeContext)
	a.router.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, routeContext)))
}

// setPattern stores the template of the matched route in r.
func (a *Adapter) setPattern(r *http.Request, routeContext *chi.Context) {
	pattern := routeContext.RoutePattern()
	if pattern == "" || strings.HasSuffix(pattern, "/*") {
		// Middleware may have answered before the whole route was matched.
		if resolved := a.router.Find(chi.NewRouteContext(), r.Method, r.URL.Path); resolved != "" {
			pattern = resolved
		}
	}
	if pattern != "" {
		r.Pattern = pattern
	}
}

// RegisterModules registers native Chi modules and rejects other HTTP modules.
func (a *Adapter) RegisterModules(modules []fw.Module) error {
	if a == nil || a.router == nil {
		return errors.New("chi adapter requires a router")
	}
	return fwhttp.RegisterModules[chi.Router](modules, a.router)
}

// HasRoute reports whether the router has a route for method with exactly
// pattern. The HTTP transport uses it to refuse routes that its health
// endpoints would shadow.
func (a *Adapter) HasRoute(method, pattern string) bool {
	if a == nil || a.router == nil {
		return false
	}
	err := chi.Walk(a.router, func(routeMethod, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if routeMethod == method && route == pattern {
			return errRouteFound
		}
		return nil
	})
	return errors.Is(err, errRouteFound)
}

// errRouteFound ends the route walk in HasRoute.
var errRouteFound = errors.New("route found")

var _ fwhttp.Adapter = (*Adapter)(nil)
