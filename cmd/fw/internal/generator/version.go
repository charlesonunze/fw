package generator

import "runtime/debug"

// readBuildInfo is debug.ReadBuildInfo, replaced in tests.
var readBuildInfo = debug.ReadBuildInfo

// CLIVersion returns the version Go recorded in this binary for the CLI's
// module: the release, such as v0.6.0, for a build at its tag or a go
// install of it; a pseudo-version for another commit, ending in +dirty when
// the checkout had changes; or (devel) when Go recorded none, as for go run.
func CLIVersion() string {
	if info, ok := readBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}
