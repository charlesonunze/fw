package generator

import (
	"fmt"
	"go/version"
	"io"
	"path/filepath"
	"strings"
)

// dockerData fills the Dockerfile template.
type dockerData struct {
	GoRelease string // the Go minor release to build with, such as 1.26
	Port      string // the port the app listens on, such as 8080
}

// writeDockerFiles writes the Dockerfile and .dockerignore of the project in
// dir, whose app listens on port, such as 8080. The image builds with the
// newest patch release of the Go minor release that go.mod names, so it
// gets that release's security fixes.
func writeDockerFiles(w io.Writer, dir, port string) error {
	goVersion, err := readGoVersion(filepath.Join(dir, "go.mod"))
	if err != nil {
		return err
	}
	data := dockerData{GoRelease: strings.TrimPrefix(version.Lang("go"+goVersion), "go"), Port: port}
	fmt.Fprintf(w, "  create Dockerfile\n")
	if err := writeTemplate(filepath.Join(dir, "Dockerfile"), dockerfileTmpl, data); err != nil {
		return err
	}
	fmt.Fprintf(w, "  create .dockerignore\n")
	return writeTemplate(filepath.Join(dir, ".dockerignore"), dockerignore, nil)
}

// dockerfileTmpl builds a static binary and runs it as the non-root user of
// a distroless image, which has no shell, so the image has no HEALTHCHECK:
// orchestrators probe /health/live and /health/ready instead.
var dockerfileTmpl = `# syntax=docker/dockerfile:1

FROM golang:{{ .GoRelease }}-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./cmd

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/app /app
USER nonroot:nonroot
EXPOSE {{ .Port }}
ENTRYPOINT ["/app"]
`

// dockerignore keeps secrets, build output and decoupled services out of
// the build context.
const dockerignore = `.git
.env*
tmp/
microservices/
`
