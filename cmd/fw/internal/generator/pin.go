package generator

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

// adapterModule returns the module path of a router's adapter.
func adapterModule(router string) string {
	return "github.com/charlesonunze/fw/adapters/" + router
}

// pinnedVersion returns the version of fw's modules that generated code
// requires: the CLI's own, since every fw module shares one version number.
// It returns "" for a development build, which has no release to pin.
func pinnedVersion() string {
	version := CLIVersion()
	if semver.IsValid(version) && semver.Canonical(version) == version && semver.Prerelease(version) == "" {
		return version
	}
	return ""
}

// pinFWModules makes the Go module in dir require the CLI's version of each
// fw module in paths, so that generated code builds against the release it
// was written for. A development build pins nothing, and leaves go mod tidy
// to pick the latest releases.
func pinFWModules(w io.Writer, dir string, paths ...string) error {
	version := pinnedVersion()
	if version == "" {
		fmt.Fprintf(w, "  note   this CLI is a development build (%s), so go mod tidy picks the latest fw releases\n", CLIVersion())
		return nil
	}
	args := []string{"mod", "edit"}
	for _, path := range paths {
		args = append(args, "-require="+path+"@"+version)
	}
	fmt.Fprintf(w, "  edit   go mod (fw %s)\n", version)
	if err := runGo(dir, args...); err != nil {
		return fmt.Errorf("require fw %s: %w", version, err)
	}
	return nil
}

// requireGRPCTransport pins the gRPC transport module the first time gRPC
// code is added to the project in the current directory. It leaves alone a
// project that already requires or replaces the transport, and one that
// builds against a local fw. It runs once the code is written, so if it
// can't update go.mod it says what to run instead of failing.
func requireGRPCTransport(w io.Writer) {
	if err := pinGRPCTransport(w); err != nil {
		fmt.Fprintf(w, "  warn   %v: run 'go get %s@%s'\n", err, grpcTransportModule, pinnedVersion())
	}
}

func pinGRPCTransport(w io.Writer) error {
	content, err := os.ReadFile("go.mod")
	if err != nil {
		return fmt.Errorf("read go.mod: %w", err)
	}
	file, err := modfile.Parse("go.mod", content, nil)
	if err != nil {
		return fmt.Errorf("parse go.mod: %w", err)
	}
	for _, replace := range file.Replace {
		if replace.Old.Path == fwImportPath || replace.Old.Path == grpcTransportModule {
			return nil
		}
	}
	for _, require := range file.Require {
		if require.Mod.Path == grpcTransportModule {
			return nil
		}
	}
	return pinFWModules(w, ".", grpcTransportModule)
}
