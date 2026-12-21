package generator

import (
	"runtime/debug"
	"testing"
)

func TestCLIVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		noInfo  bool
		want    string
	}{
		{name: "release", version: "v0.6.0", want: "v0.6.0"},
		{name: "another commit", version: "v0.6.1-0.20261221134826-210d9d9905b6", want: "v0.6.1-0.20261221134826-210d9d9905b6"},
		{name: "uncommitted changes", version: "v0.6.1-0.20261221134826-210d9d9905b6+dirty", want: "v0.6.1-0.20261221134826-210d9d9905b6+dirty"},
		{name: "go run", version: "(devel)", want: "(devel)"},
		{name: "no version", version: "", want: "(devel)"},
		{name: "no build info", noInfo: true, want: "(devel)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setCLIVersion(t, tt.version)
			if tt.noInfo {
				readBuildInfo = func() (*debug.BuildInfo, bool) { return nil, false }
			}
			if got := CLIVersion(); got != tt.want {
				t.Errorf("CLIVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

// setCLIVersion makes the binary's build info report version for the rest
// of the test.
func setCLIVersion(t *testing.T, version string) {
	t.Helper()
	saved := readBuildInfo
	t.Cleanup(func() { readBuildInfo = saved })
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Path: "github.com/charlesonunze/fw/cmd/fw", Version: version}}, true
	}
}
