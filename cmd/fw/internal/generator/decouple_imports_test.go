package generator

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSourceImports(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "internal/service.go", `package service

import (
	db "example.com/app/internal/database"
	_ "example.com/app/internal/database"
	. "example.com/app/shared"
	"example.com/app"
	"example.com/application/internal/database"
	"example.com/app-extra/internal/database"
	"example.com/other/internal/database"
	"user-service/internal/pb"
	"context"
)

const documentation = "example.com/app/internal/not_an_import"
`)
	writeFixture(t, "internal/nested/helper_test.go", `package nested

import "example.com/app/internal/testsupport"
`)
	writeFixture(t, "internal/platform_windows.go", `//go:build windows

package service

//line original.go:100
import _ "example.com/app/internal/platform"
`)
	writeFixture(t, "internal/notes.txt", "example.com/app/internal/not_go")

	files, others, err := readTree("internal")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{filepath.FromSlash("internal/notes.txt")}; !slices.Equal(others, want) {
		t.Errorf("other files = %v, want %v", others, want)
	}
	contract, err := parseGo("internal/ledger_service.go", []byte("package ledger\n\nimport \"example.com/app/money\"\n\ntype Total money.Amount\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := decoupledProject{
		DecoupleConfig: DecoupleConfig{ModulePath: "example.com/service"},
		source:         "example.com/app",
		copied:         files,
		standIns:       []standIn{{names: names{Dir: "ledger"}, files: []*projectFile{contract}}},
	}
	got := p.sourceImports()
	want := []brokenLine{
		{filepath.FromSlash("internal/nested/helper_test.go"), 3, "example.com/app/internal/testsupport"},
		{filepath.FromSlash("internal/platform_windows.go"), 6, "example.com/app/internal/platform"},
		{filepath.FromSlash("internal/service.go"), 4, "example.com/app/internal/database"},
		{filepath.FromSlash("internal/service.go"), 5, "example.com/app/internal/database"},
		{filepath.FromSlash("internal/service.go"), 6, "example.com/app/shared"},
		{filepath.FromSlash("internal/service.go"), 7, "example.com/app"},
		{"internal/ledger_service.go", 3, "example.com/app/money"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("imports = %+v, want %+v", got, want)
	}
}

func TestReadTreeRejectsInvalidFiles(t *testing.T) {
	t.Run("malformed import", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeFixture(t, "output/broken.go", "package broken\nimport (")
		if _, _, err := readTree("output"); err == nil {
			t.Fatal("accepted malformed imports")
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		if _, _, err := readTree(filepath.Join(t.TempDir(), "missing")); !os.IsNotExist(err) {
			t.Fatalf("error = %v, want missing directory", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeFixture(t, "outside.go", "package outside\n")
		if err := os.Mkdir("output", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../outside.go", "output/linked.go"); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, _, err := readTree("output"); err == nil || !strings.Contains(err.Error(), "non-regular") {
			t.Fatalf("error = %v, want non-regular file", err)
		}
	})
}

func TestDecoupleReportsRemainingSourceImports(t *testing.T) {
	for _, tt := range []struct{ name, transport, router string }{
		{"chi", "http", routerChi},
		{"gin", "http", routerGin},
		{"grpc", "grpc", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
			cfg := ModuleConfig{Router: tt.router}
			if tt.transport == "grpc" {
				cfg.Transport = ModuleTransportNone
			}
			for _, name := range []string{"order", "user"} {
				if err := NewModule(io.Discard, name, "example.com/app", cfg); err != nil {
					t.Fatal(err)
				}
			}
			if tt.transport == "grpc" {
				writeFixture(t, "internal/modules/order/order_grpc.go", `package order
import "google.golang.org/grpc"
func (*Module) RegisterGRPC(*grpc.Server) {}
`)
			}
			const source = `package order

import (
	_ "example.com/app/internal/database"
	_ "example.com/app/internal/modules/order/pb"
	_ "example.com/app/internal/modules/user"
	_ "example.com/app/internal/services/postgres"
)
`
			writeFixture(t, "internal/modules/order/order_dependencies.go", source)
			writeFixture(t, "internal/modules/order/pb/types.go", "package pb\n")
			writeFixture(t, "internal/database/schema.go", "package database\n")

			var buffer bytes.Buffer
			if err := DecoupleModule(&buffer, "order", "example.com/app", DecoupleConfig{ModulePath: "example.com/order-service", Output: "output", Port: ":8081", Transport: tt.transport, Router: tt.router}); err != nil {
				t.Fatal(err)
			}
			output := buffer.String()
			for _, want := range []string{
				"copied Go files still import source-project packages:",
				filepath.FromSlash("output/internal/modules/order/order_dependencies.go") + ":4: example.com/app/internal/database",
				// The rewritten imports sort after the ones left.
				filepath.FromSlash("output/internal/modules/order/order_dependencies.go") + ":5: example.com/app/internal/services/postgres",
				"These imports were not migrated.",
				"A replace directive does not bypass Go's internal-package visibility rules.",
				"Resolve the source-project imports listed above",
			} {
				if !strings.Contains(output, want) {
					t.Errorf("output missing %q:\n%s", want, output)
				}
			}
			for _, rewritten := range []string{"example.com/app/internal/modules/order/pb", "example.com/app/internal/modules/user\n"} {
				if strings.Contains(output, rewritten) {
					t.Errorf("reported %s, which was rewritten:\n%s", strings.TrimSpace(rewritten), output)
				}
			}
			original, err := os.ReadFile("internal/modules/order/order_dependencies.go")
			if err != nil || string(original) != source {
				t.Fatalf("source changed: %q, %v", original, err)
			}
			copied, err := os.ReadFile("output/internal/modules/order/order_dependencies.go")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{
				"example.com/order-service/internal/modules/order/pb",
				"example.com/app/internal/database",
				"example.com/order-service/internal/modules/user",
				"example.com/app/internal/services/postgres",
			} {
				if !strings.Contains(string(copied), want) {
					t.Errorf("unexpected import rewrite: missing %q in %s", want, copied)
				}
			}
			if _, err := os.Stat("output/internal/database"); !os.IsNotExist(err) {
				t.Fatalf("shared database package was copied: %v", err)
			}
		})
	}
}

func TestDecoupleDoesNotWarnForSelfContainedModule(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
	if err := NewModule(io.Discard, "user", "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	writeDecoupleAssetFixture(t)
	var buffer bytes.Buffer
	if err := DecoupleModule(&buffer, "user", "example.com/app", DecoupleConfig{ModulePath: "example.com/user-service", Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
		t.Fatal(err)
	}
	output := buffer.String()
	if strings.Contains(output, "warn") || strings.Contains(output, "source-project imports") {
		t.Fatalf("unexpected diagnostic for self-contained module:\n%s", output)
	}
}

// TestDecoupleIntoTheSourcesModulePath checks a new module path inside the
// source project's, as a service in the same repository has, and one equal to
// it. The new project's own packages then look like the source project's.
func TestDecoupleIntoTheSourcesModulePath(t *testing.T) {
	for _, modulePath := range []string{"example.com/app/microservices/order", "example.com/app"} {
		t.Run(modulePath, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFixture(t, "go.mod", "module example.com/app\n\ngo 1.26.9\n")
			for _, name := range []string{"order", "user"} {
				if err := NewModule(io.Discard, name, "example.com/app", ModuleConfig{Router: routerChi}); err != nil {
					t.Fatal(err)
				}
			}
			writeFixture(t, "internal/modules/order/order_dependencies.go", `package order

import (
	_ "example.com/app/internal/database"
	_ "example.com/app/internal/modules/order/pb"
	_ "example.com/app/internal/modules/user"
	_ "example.com/app/internal/modules/user/pb"
)
`)
			var summary bytes.Buffer
			if err := DecoupleModule(&summary, "order", "example.com/app", DecoupleConfig{ModulePath: modulePath, Output: "output", Port: ":8081", Transport: "http", Router: routerChi}); err != nil {
				t.Fatal(err)
			}
			dependencies := "         " + filepath.FromSlash("output/internal/modules/order/order_dependencies.go")
			want := "import source-project packages:\n" +
				dependencies + ":4: example.com/app/internal/database\n" +
				dependencies + ":%d: example.com/app/internal/modules/user/pb\n" +
				"         These imports"
			line := 5 // the moved imports sort after the ones left
			if modulePath == "example.com/app" {
				line = 7
			}
			if want := fmt.Sprintf(want, line); !strings.Contains(summary.String(), want) {
				t.Errorf("summary missing %q:\n%s", want, summary.String())
			}
		})
	}
}
