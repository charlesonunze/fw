package generator

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGeneratedProjectsCompile generates modules and services with tricky
// valid names, adds transports to two modules, wires the services into
// cmd/main.go exactly as the CLI's output says, then builds, vets and tests
// the project. fw generate module registers modules itself, through the
// modules file. It guards every template.
func TestGeneratedProjectsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated project compilation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)
	protoErr := checkProtoTools()

	modules := []struct{ name, transport string }{
		{"order-item", ModuleTransportHTTP},
		{"category", ModuleTransportHTTP},
		{"status", ModuleTransportGRPC},
		{"http-client", ModuleTransportHTTP},
		{"oauth2", ModuleTransportNone},
		{"s3-bucket", ModuleTransportHTTP},
		{"user2", ModuleTransportHTTP},
		{"json", ModuleTransportHTTP},
		{strings.Repeat("a", maxNameLength), ModuleTransportHTTP},
	}
	services := []string{"rate-limiter", "http-cache", "s3-uploader"}

	for _, router := range []string{routerChi, routerGin} {
		t.Run(router, func(t *testing.T) {
			workspace := t.TempDir()
			t.Chdir(workspace)
			modulePath := "example.com/" + router + "-app"
			if err := NewProject(io.Discard, "app", modulePath, router, root); err != nil {
				t.Fatalf("NewProject() error = %v", err)
			}
			t.Chdir(filepath.Join(workspace, "app"))

			for _, module := range modules {
				if module.transport == ModuleTransportGRPC && protoErr != nil {
					t.Logf("skipping gRPC module %s: %v", module.name, protoErr)
					continue
				}
				var output bytes.Buffer
				if err := NewModule(&output, module.name, modulePath, ModuleConfig{Transport: module.transport}); err != nil {
					t.Fatalf("NewModule(%q) error = %v", module.name, err)
				}
				if !strings.Contains(output.String(), "  update "+modulesFile+"\n") {
					t.Fatalf("NewModule(%q) didn't add the module to %s:\n%s", module.name, modulesFile, output.String())
				}
			}
			// Add a transport to a module without one, and another to a
			// module that has one, as fw generate transport does.
			if err := AddTransport(io.Discard, "oauth2", modulePath, ModuleConfig{Transport: ModuleTransportHTTP}); err != nil {
				t.Fatalf("AddTransport(oauth2, http) error = %v", err)
			}
			if protoErr == nil {
				if err := AddTransport(io.Discard, "category", modulePath, ModuleConfig{Transport: ModuleTransportGRPC}); err != nil {
					t.Fatalf("AddTransport(category, grpc) error = %v", err)
				}
			}
			// Add transports to a module that its author has reworked.
			renameModuleByHand(t, modulePath)
			if err := AddTransport(io.Discard, "shipping", modulePath, ModuleConfig{Transport: ModuleTransportHTTP}); err != nil {
				t.Fatalf("AddTransport(shipping, http) error = %v", err)
			}
			if protoErr == nil {
				if err := AddTransport(io.Discard, "shipping", modulePath, ModuleConfig{Transport: ModuleTransportGRPC}); err != nil {
					t.Fatalf("AddTransport(shipping, grpc) error = %v", err)
				}
			}
			var imports, code []string
			for _, service := range services {
				var output bytes.Buffer
				if err := NewService(&output, service, modulePath); err != nil {
					t.Fatalf("NewService(%q) error = %v", service, err)
				}
				importLine, lines := wiringFromOutput(t, output.String())
				imports, code = append(imports, importLine), append(code, lines...)
			}
			wireMain(t, imports, code)

			for _, args := range [][]string{
				{"mod", "tidy"},
				{"build", "./..."},
				{"vet", "./..."},
				{"test", "-count=1", "./..."},
			} {
				if err := runGo(".", args...); err != nil {
					t.Fatalf("go %s in the generated %s project: %v", strings.Join(args, " "), router, err)
				}
			}
		})
	}
}

// renameModuleByHand generates a module and reworks it as its author might:
// the directory becomes shipping while the package stays shipment, the
// files lose their prefix, the type Shipment becomes Parcel, and const Name
// changes. Commands that work on the module must read all of that from its
// code.
func renameModuleByHand(t *testing.T, modulePath string) {
	t.Helper()
	if err := NewModule(io.Discard, "shipment", modulePath, ModuleConfig{Transport: ModuleTransportNone}); err != nil {
		t.Fatalf("NewModule(shipment) error = %v", err)
	}
	from, to := filepath.Join("internal", "modules", "shipment"), filepath.Join("internal", "modules", "shipping")
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(to)
	if err != nil {
		t.Fatal(err)
	}
	replacer := strings.NewReplacer(
		"Shipment", "Parcel",
		`Name fw.ModuleName = "shipment"`, `Name fw.ModuleName = "shipping-v2"`,
		modulePath+"/internal/modules/shipment", modulePath+"/internal/modules/shipping",
	)
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(to, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(to, entry.Name())); err != nil {
			t.Fatal(err)
		}
		renamed := filepath.Join(to, strings.TrimPrefix(entry.Name(), "shipment_"))
		if err := os.WriteFile(renamed, []byte(replacer.Replace(string(content))), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	content, err := os.ReadFile(modulesFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modulesFile, []byte(replacer.Replace(string(content))), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wiringFromOutput returns the import and the lines of code that a
// generator's output says to add to cmd/main.go.
func wiringFromOutput(t *testing.T, output string) (string, []string) {
	t.Helper()
	lines := strings.Split(output, "\n")
	for i, line := range lines {
		importLine, ok := strings.CutPrefix(line, "  import ")
		if !ok {
			continue
		}
		var code []string
		for _, line := range lines[i+1:] {
			if strings.HasPrefix(line, "  ") {
				code = append(code, strings.TrimPrefix(line, "  "))
			} else if line != "" && len(code) > 0 {
				break
			}
		}
		if len(code) == 0 {
			t.Fatalf("no wiring code after the import in:\n%s", output)
		}
		return importLine, code
	}
	t.Fatalf("no import in the generator's output:\n%s", output)
	return "", nil
}

// wireMain adds imports and registration code to the generated cmd/main.go.
func wireMain(t *testing.T, imports, code []string) {
	t.Helper()
	path := filepath.Join("cmd", "main.go")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	main := string(content)
	const importBlock = "import (\n"
	const start = "\tif err := app.Start(ctx); err != nil {"
	if !strings.Contains(main, importBlock) || !strings.Contains(main, start) {
		t.Fatalf("cmd/main.go has changed shape:\n%s", main)
	}
	main = strings.Replace(main, importBlock, importBlock+"\t"+strings.Join(imports, "\n\t")+"\n", 1)
	main = strings.Replace(main, start, "\t"+strings.Join(code, "\n\t")+"\n\n"+start, 1)
	if err := os.WriteFile(path, []byte(main), 0o644); err != nil {
		t.Fatal(err)
	}
}
