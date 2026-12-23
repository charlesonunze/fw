package fwhttp_test

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"time"

	"github.com/charlesonunze/fw"
	fwhttp "github.com/charlesonunze/fw/transport/http"
)

// muxAdapter lets modules add their routes to a [http.ServeMux].
type muxAdapter struct{ *http.ServeMux }

func (a muxAdapter) RegisterModules(modules []fw.Module) error {
	return fwhttp.RegisterModules[*http.ServeMux](modules, a.ServeMux)
}

// greetingModule has one route.
type greetingModule struct{}

func (greetingModule) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /greeting/{name}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hello, %s!", r.PathValue("name"))
	})
}

func (greetingModule) Name() fw.ModuleName                  { return "greeting" }
func (greetingModule) Imports() []fw.ModuleName             { return nil }
func (greetingModule) Register(*fw.Deps) error              { return nil }
func (greetingModule) Init(context.Context, *fw.Deps) error { return nil }
func (greetingModule) Health(context.Context) error         { return nil }
func (greetingModule) Close() error                         { return nil }

// This adapter is for net/http's own router. Those for chi and gin are in
// adapters/chi and adapters/gin.
func ExampleAdapter() {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	transport := fwhttp.New(muxAdapter{http.NewServeMux()}, fwhttp.Config{
		Addr: "127.0.0.1:0", // Any free port. An app picks one, such as ":8080".
	})
	app := fw.New(fw.Config{
		Logger:     slog.New(slog.DiscardHandler),
		Transports: []fw.Transport{transport},
	})
	if err := app.RegisterModules(greetingModule{}); err != nil {
		log.Fatal(err)
	}

	go func() {
		defer stop()
		fmt.Println(get(transport, "/greeting/ada"))
	}()
	if err := app.Start(ctx); err != nil {
		log.Fatal(err)
	}
	// Output: Hello, ada!
}

// get requests path from the application once its port is open.
func get(transport *fwhttp.Transport, path string) string {
	for transport.Addr() == nil {
		time.Sleep(time.Millisecond)
	}
	response, err := http.Get("http://" + transport.Addr().String() + path)
	if err != nil {
		log.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		log.Fatal(err)
	}
	return string(body)
}
