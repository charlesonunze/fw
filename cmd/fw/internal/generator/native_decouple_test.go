package generator

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeHTTPDecoupling(t *testing.T) {
	if testing.Short() {
		t.Skip("generated application integration test")
	}
	t.Setenv("GOWORK", "off")
	for _, router := range []string{routerChi, routerGin} {
		t.Run(router, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
			if err := writeRouterMetadata(".", router); err != nil {
				t.Fatal(err)
			}
			if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{}); err != nil {
				t.Fatal(err)
			}
			writeDecoupleAssetFixture(t)
			output := filepath.Join("microservices", "user")
			if err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: output, Port: ":8081", Transport: "http", LocalFW: frameworkRoot(t)}); err != nil {
				t.Fatal(err)
			}
			if got, err := ResolveRouter(output, ""); err != nil || got != router {
				t.Fatalf("router = %q, %v", got, err)
			}
			writeNativeRouteTest(t, output, "example.com/user-service/internal/modules/user", router)
			if err := runGo(output, "mod", "tidy"); err != nil {
				t.Fatal(err)
			}
			if err := runGo(output, "test", "./..."); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDecoupleRejectsWrongNativeRouterBeforeWriting(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerGin}); err != nil {
		t.Fatal(err)
	}
	err := DecoupleModule(io.Discard, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi})
	if err == nil || !strings.Contains(err.Error(), "fwchi.Module") {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat("output"); !os.IsNotExist(err) {
		t.Fatalf("created output: %v", err)
	}
}
