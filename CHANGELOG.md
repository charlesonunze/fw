# Changelog

fw, the gRPC transport, the chi and gin adapters and the CLI are released together, with one version. For v0.5.0 and older, see the [releases](../../releases).

## Unreleased

### Breaking changes

In your app:

- **All modules share one version.** The adapters go from v0.3.0 straight to fw's version, so upgrade them together, then run `go mod tidy`.
- **Go 1.26.10 is the minimum.** It was 1.25.13.
- **The gRPC transport and the CLI are Go modules of their own,** so an app without gRPC no longer depends on it. Import paths and the install command stay the same, and `go mod tidy` adds the gRPC module if you use it.
- **fw logs through `*slog.Logger`.** `Config.Logger`, `Deps.Logger` and `TransportDeps.Logger` have that type now. If you wrote your own `fw.Logger`, turn it into a `slog.Handler` and pass `slog.New(handler)`. `fw.Logger` stays as a deprecated alias.
- **`RegisterModules` returns an error.** Like `RegisterService`, it fails after `Start`, because fw would never start or close what you add then.
- **fw no longer logs errors from stopping and closing.** `Start` returns them, as before, so log what it returns.
- **Shutdown ends early when something doesn't stop.** fw used to close everything anyway, even a database that was still in use. Now it leaves the rest open, and `Start` returns an error that matches `ErrShutdownIncomplete`. Let the process exit then.
- **Health endpoints run before your middleware and routes.** Auth middleware can't block a probe anymore, and doesn't protect the endpoints either. They name your modules and services only with `Health.ShowDetails` in `fwhttp.Config`. A route of your own at `/health/live` or `/health/ready` stops the app from starting: move it, or set `Health.LivePath` and `Health.ReadyPath`.
- **Requests have limits.** A body over 4 MiB gets a 413; `MaxBodyBytes` changes that. A client has 60 seconds to send a request to the HTTP server that fw creates. It can open 1,000 streams per connection to the gRPC server that fw creates; `grpc.MaxConcurrentStreams` in `ServerOptions` changes that.
- **`fwhttp.Adapter` has no `RegisterHealth`.** If you wrote an adapter, delete the method. Add `HasRoute`, so that fw can find routes that clash with the health endpoints.

In the CLI:

- **`fw decouple` needs the new service's module path,** from `--module` or its prompt. It also keeps the module in `internal/modules/<name>/`, where it used to move it to `internal/`.
- **New modules get different names.** Routes aren't plural anymore, so `user` is served at `/user`. `order-item` is a valid name now, with the package `orderitem` and the route `/order-item`. Proto files go in `proto/<package>/v1/`. Your existing modules keep their names and keep working.

### New

In your app:

- **A panic no longer kills the app.** fw recovers panics in hooks, runners and handlers, and logs the stack. After one in a hook or runner, the app shuts down in order, and `Start` returns an error that wraps `*fw.PanicError`. After one in a handler, the client gets a 500, or `Internal` over gRPC.
- **Readiness checks cost less.** They run at the same time, probes share one result for a second, and a slow optional check can't hold up the answer.
- **`FinalizationTimeout`** keeps part of the shutdown time for services that finish last, such as telemetry exporters.
- **`ServerOptions`** adds TLS, interceptors or keepalive to the gRPC server that fw creates. If you build the server yourself, `fwgrpc.UnaryRecovery` and `fwgrpc.StreamRecovery` recover its panics.

In the CLI:

- **`modules.All()`** lists a new project's modules, and `fw generate module` adds each new one.
- **`fw generate transport`** adds HTTP or gRPC to an existing module. If the module comes from v0.5.0, it says what to change first.
- **New modules have a create endpoint and a test.** New services have a test.
- **New projects have a Dockerfile** that builds a small image, which doesn't run as root.
- **`fw decouple` writes a stand-in for each module the new service depends on,** with the same `Name` and `Service`, so its code compiles. You fill in the calls.
- **New projects use the CLI's own version of fw.** `fw version` prints it, and fw warns you when a project uses a different minor version.
- **`fw generate proto` needs only `protoc`.** Its Go plugins come from the project's `go.mod`.

### Fixed

- The CLI refuses a name that would generate code that doesn't compile, and says why.
- `fw generate proto` regenerates every proto file of the project, whatever its name or folder in `proto/`.
- `fw decouple` also copies files that aren't Go code, and lists the imports of the old project that are left.
- The generated in-memory repository returns copies, so changing a result doesn't change what's stored. Generated handlers answer 404 only when the entity doesn't exist.
- `fw dev -- <arguments>` passes the arguments to the app. In new projects, the app gets time to shut down on a reload.
- Generated gin apps start in release mode, unless `GIN_MODE` is set.
- A command that fails no longer prints its whole help text.
- chi and `golang.org/x/net` are updated to versions without known vulnerabilities.
