package fwhttp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/charlesonunze/fw"
)

const (
	defaultLivePath  = "/health/live"
	defaultReadyPath = "/health/ready"
)

// HealthConfig configures the liveness and readiness endpoints. The transport
// serves them ahead of Config.Middleware and the router, so middleware such as
// authentication never blocks a probe. They answer GET and HEAD, and other
// methods get 405.
//
// When the adapter implements RouteChecker, Prepare fails if the router has a
// route at either path. Other adapters' routes at those paths are shadowed.
type HealthConfig struct {
	// LivePath is the liveness endpoint, "/health/live" by default. It
	// answers 200 while the process is serving.
	LivePath string
	// ReadyPath is the readiness endpoint, "/health/ready" by default. It
	// answers 200 while the application is ready and 503 otherwise.
	ReadyPath string
	// ShowDetails adds the status of every module and service to the
	// readiness body. It is off by default because the names describe the
	// application's internals.
	ShowDetails bool
}

func (c HealthConfig) withDefaults() HealthConfig {
	if c.LivePath == "" {
		c.LivePath = defaultLivePath
	}
	if c.ReadyPath == "" {
		c.ReadyPath = defaultReadyPath
	}
	return c
}

func (c HealthConfig) validate() error {
	for _, endpoint := range c.endpoints() {
		if !strings.HasPrefix(endpoint.path, "/") {
			return fmt.Errorf("http health %s %q must start with \"/\"", endpoint.setting, endpoint.path)
		}
	}
	if c.LivePath == c.ReadyPath {
		return fmt.Errorf("http health LivePath and ReadyPath are both %q; they must differ", c.LivePath)
	}
	return nil
}

type healthEndpoint struct {
	path    string
	name    string
	setting string
}

func (c HealthConfig) endpoints() []healthEndpoint {
	return []healthEndpoint{
		{path: c.LivePath, name: "liveness", setting: "LivePath"},
		{path: c.ReadyPath, name: "readiness", setting: "ReadyPath"},
	}
}

// routeMethods are the methods checked for routes that the health endpoints
// would shadow. The endpoints take every request to their paths.
var routeMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
	http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace,
}

// checkHealthRoutes fails if adapter has a route that the health endpoints
// would shadow. Adapters that cannot list their routes are not checked.
func checkHealthRoutes(adapter Adapter, config HealthConfig) error {
	checker, ok := adapter.(RouteChecker)
	if !ok {
		return nil
	}
	for _, endpoint := range config.endpoints() {
		for _, method := range routeMethods {
			if checker.HasRoute(method, endpoint.path) {
				return fmt.Errorf("http route %s %s conflicts with the %s endpoint; move the route or set fwhttp.Config.Health.%s",
					method, endpoint.path, endpoint.name, endpoint.setting)
			}
		}
	}
	return nil
}

// serveHealth answers the health endpoints and passes every other request to
// next.
func serveHealth(config HealthConfig, health func(context.Context) fw.HealthReport, next http.Handler) http.Handler {
	live := livenessHandler()
	ready := readinessHandler(health, config.ShowDetails)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var endpoint http.HandlerFunc
		switch r.URL.Path {
		case config.LivePath:
			endpoint = live
		case config.ReadyPath:
			endpoint = ready
		default:
			next.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		endpoint(w, r)
	})
}

func livenessHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
}

type componentHealthStatus struct {
	Status string `json:"status"`
}

type readinessSummary struct {
	Status string `json:"status"`
}

type readinessResponse struct {
	Status   string                           `json:"status"`
	Modules  map[string]componentHealthStatus `json:"modules"`
	Services map[string]componentHealthStatus `json:"services"`
}

func readinessHandler(health func(context.Context) fw.HealthReport, showDetails bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		report := health(r.Context())
		status := "ok"
		if !report.Healthy || report.Degraded {
			status = "degraded"
		}
		var body any = readinessSummary{Status: status}
		if showDetails {
			body = readinessResponse{
				Status:   status,
				Modules:  componentStatuses(report.Modules),
				Services: componentStatuses(report.Services),
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if !report.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(body)
	}
}

func componentStatuses(components map[string]bool) map[string]componentHealthStatus {
	statuses := make(map[string]componentHealthStatus, len(components))
	for name, healthy := range components {
		status := "error"
		if healthy {
			status = "ok"
		}
		statuses[name] = componentHealthStatus{Status: status}
	}
	return statuses
}
