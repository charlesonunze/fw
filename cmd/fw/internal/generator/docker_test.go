package generator

import (
	"go/version"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNewAndDecoupleWriteTheSameDockerfile creates a project, decouples a
// module of it, and checks that both images are built and run the same way.
func TestNewAndDecoupleWriteTheSameDockerfile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping project generation in short mode")
	}
	t.Setenv("GOWORK", "off")
	root := frameworkRoot(t)
	workspace := t.TempDir()
	t.Chdir(workspace)
	if err := NewProject(io.Discard, "shop", "example.com/shop", routerChi, root); err != nil {
		t.Fatalf("NewProject() error = %v", err)
	}
	t.Chdir(filepath.Join(workspace, "shop"))
	if err := NewModule(io.Discard, "order", "example.com/shop", ModuleConfig{}); err != nil {
		t.Fatalf("NewModule() error = %v", err)
	}
	if err := DecoupleModule(io.Discard, "order", "example.com/shop", DecoupleConfig{ModulePath: "example.com/order-service", Port: ":8081", Transport: "http", LocalFW: root}); err != nil {
		t.Fatalf("DecoupleModule() error = %v", err)
	}

	project := assertDockerFiles(t, ".", "8080")
	decoupled := assertDockerFiles(t, filepath.Join("microservices", "order"), "8081")
	if strings.Replace(decoupled, "EXPOSE 8081", "EXPOSE 8080", 1) != project {
		t.Errorf("the Dockerfiles differ apart from the port:\n%s\n%s", project, decoupled)
	}
}

// assertDockerFiles checks the Dockerfile and .dockerignore of the project
// in dir, whose app listens on port, and returns the Dockerfile.
func assertDockerFiles(t *testing.T, dir, port string) string {
	t.Helper()
	goVersion, err := readGoVersion(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"FROM golang:" + strings.TrimPrefix(version.Lang("go"+goVersion), "go") + "-alpine AS build\n",
		"RUN CGO_ENABLED=0 go build -trimpath -ldflags=\"-s -w\" -o /out/app ./cmd\n",
		"FROM gcr.io/distroless/static-debian13:nonroot\n",
		"USER nonroot:nonroot\n",
		"EXPOSE " + port + "\n",
		"ENTRYPOINT [\"/app\"]\n",
	} {
		if !strings.Contains(string(dockerfile), want) {
			t.Errorf("%s/Dockerfile missing %q:\n%s", dir, want, dockerfile)
		}
	}
	if strings.Contains(string(dockerfile), "HEALTHCHECK") {
		t.Errorf("%s/Dockerfile has a HEALTHCHECK, which distroless can't run:\n%s", dir, dockerfile)
	}
	ignored, err := os.ReadFile(filepath.Join(dir, ".dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".git\n", ".env*\n", "tmp/\n", "microservices/\n"} {
		if !strings.Contains(string(ignored), want) {
			t.Errorf("%s/.dockerignore missing %q:\n%s", dir, want, ignored)
		}
	}
	return string(dockerfile)
}
