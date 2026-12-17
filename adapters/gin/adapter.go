// Package gin connects native Gin HTTP modules to fw's HTTP transport.
package gin

import (
	"errors"
	"net/http"

	"github.com/charlesonunze/fw"
	fwhttp "github.com/charlesonunze/fw/transport/http"
	"github.com/gin-gonic/gin"
)

// Module exposes native Gin routes. Handlers and middleware use gin.Context.
type Module interface {
	RegisterRoutes(gin.IRouter)
}

// Adapter registers module routes on a caller-configured Gin engine.
type Adapter struct {
	engine *gin.Engine
}

// NewAdapter connects engine to an fw HTTP transport.
func NewAdapter(engine *gin.Engine) *Adapter {
	return &Adapter{engine: engine}
}

func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.engine.ServeHTTP(w, r)
}

// RegisterModules registers native Gin modules and rejects other HTTP modules.
func (a *Adapter) RegisterModules(modules []fw.Module) error {
	if a == nil || a.engine == nil {
		return errors.New("gin adapter requires an engine")
	}
	return fwhttp.RegisterModules[gin.IRouter](modules, a.engine)
}

// HasRoute reports whether the engine has a route for method with exactly
// pattern. The HTTP transport uses it to refuse routes that its health
// endpoints would shadow.
func (a *Adapter) HasRoute(method, pattern string) bool {
	if a == nil || a.engine == nil {
		return false
	}
	for _, route := range a.engine.Routes() {
		if route.Method == method && route.Path == pattern {
			return true
		}
	}
	return false
}

// RegisterHealth exposes the HTTP transport's health handlers.
//
// Deprecated: Since fw v0.5.1 the HTTP transport serves its health endpoints
// itself and does not call RegisterHealth. It remains for fw v0.5.0.
func (a *Adapter) RegisterHealth(live, ready http.HandlerFunc) {
	a.engine.GET("/health/live", gin.WrapF(live))
	a.engine.GET("/health/ready", gin.WrapF(ready))
}

var _ fwhttp.Adapter = (*Adapter)(nil)
