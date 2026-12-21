package fwgrpc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charlesonunze/fw"
	fwhttp "github.com/charlesonunze/fw/transport/http"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	grpc_health_v1 "google.golang.org/grpc/health/grpc_health_v1"
)

// muxAdapter is the smallest fwhttp.Adapter: modules add no routes, and the
// transport serves the health endpoints itself.
type muxAdapter struct{ *http.ServeMux }

func (muxAdapter) RegisterModules([]fw.Module) error           { return nil }
func (muxAdapter) RegisterHealth(live, ready http.HandlerFunc) {}

// readiness is the part of the HTTP readiness body this test reads.
type readiness struct {
	Services map[string]struct {
		Status string `json:"status"`
	} `json:"services"`
}

type healthProbeService struct {
	name  string
	check func(context.Context) error
}

func (s *healthProbeService) Name() string                     { return s.name }
func (s *healthProbeService) Health(ctx context.Context) error { return s.check(ctx) }
func (*healthProbeService) Close() error                       { return nil }

func TestReadinessIsolationAcrossTransports(t *testing.T) {
	httpTransport := fwhttp.New(muxAdapter{http.NewServeMux()}, fwhttp.Config{
		Addr:   "127.0.0.1:0",
		Health: fwhttp.HealthConfig{ShowDetails: true},
	})
	grpcTransport := New(Config{Addr: "127.0.0.1:0"})
	app := fw.New(fw.Config{
		Logger:     testLogger{},
		Transports: []fw.Transport{httpTransport, grpcTransport},
	})
	var slowCache, failedPostgres atomic.Bool
	cache := &healthProbeService{name: "cache", check: func(ctx context.Context) error {
		if slowCache.Load() {
			<-ctx.Done()
		}
		return ctx.Err()
	}}
	postgres := &healthProbeService{name: "postgres", check: func(ctx context.Context) error {
		if failedPostgres.Load() {
			return errors.New("postgres unavailable")
		}
		return ctx.Err()
	}}
	if err := app.RegisterService(cache, fw.OptionalReadiness()); err != nil {
		t.Fatal(err)
	}
	if err := app.RegisterService(postgres); err != nil {
		t.Fatal(err)
	}
	appCtx, cancelApp := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- app.Start(appCtx) }()
	t.Cleanup(func() {
		cancelApp()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Start() error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("application did not stop")
		}
	})

	client := &http.Client{Timeout: 3 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	startupDeadline := time.Now().Add(5 * time.Second)
	for {
		if time.Now().After(startupDeadline) {
			t.Fatal("application did not become ready")
		}
		if addr := httpTransport.Addr(); addr != nil {
			response, err := client.Get("http://" + addr.String() + "/health/ready")
			if err == nil {
				response.Body.Close()
				if response.StatusCode == http.StatusOK {
					break
				}
			}
		}
		time.Sleep(time.Millisecond)
	}
	conn, err := grpc.NewClient(
		"passthrough:///"+grpcTransport.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	grpcClient := grpc_health_v1.NewHealthClient(conn)

	for _, tt := range []struct {
		name           string
		slowCache      bool
		failedPostgres bool
		httpStatus     int
		grpcStatus     grpc_health_v1.HealthCheckResponse_ServingStatus
	}{
		{"optional timeout", true, false, http.StatusOK, grpc_health_v1.HealthCheckResponse_SERVING},
		{"required failure", true, true, http.StatusServiceUnavailable, grpc_health_v1.HealthCheckResponse_NOT_SERVING},
		{"recovered", false, false, http.StatusOK, grpc_health_v1.HealthCheckResponse_SERVING},
	} {
		t.Run(tt.name, func(t *testing.T) {
			slowCache.Store(tt.slowCache)
			failedPostgres.Store(tt.failedPostgres)
			wantCache, wantPostgres := "ok", "ok"
			if tt.slowCache {
				wantCache = "error"
			}
			if tt.failedPostgres {
				wantPostgres = "error"
			}

			// Readiness results are reused for up to a second, so poll until the
			// new dependency state shows.
			url := "http://" + httpTransport.Addr().String() + "/health/ready"
			deadline := time.Now().Add(5 * time.Second)
			for {
				status, body := getReadiness(t, client, url)
				if status == tt.httpStatus &&
					body.Services["cache"].Status == wantCache && body.Services["postgres"].Status == wantPostgres {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("HTTP readiness = %d %+v, want %d with cache %s and postgres %s",
						status, body.Services, tt.httpStatus, wantCache, wantPostgres)
				}
				time.Sleep(50 * time.Millisecond)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			result, err := grpcClient.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
			if err != nil {
				t.Fatalf("gRPC health request: %v", err)
			}
			if result.GetStatus() != tt.grpcStatus {
				t.Fatalf("gRPC status = %v, want %v", result.GetStatus(), tt.grpcStatus)
			}
		})
	}
}

func getReadiness(t *testing.T, client *http.Client, url string) (int, readiness) {
	t.Helper()
	response, err := client.Get(url)
	if err != nil {
		t.Fatalf("readiness request: %v", err)
	}
	defer response.Body.Close()
	var body readiness
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, body
}
