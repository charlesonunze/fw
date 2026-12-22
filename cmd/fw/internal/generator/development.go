package generator

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/charlesonunze/fw/cmd/fw/internal/hotreload"
)

const projectGitignore = `# Air
/tmp/
`

func writeDevelopmentFiles(w io.Writer, output string) error {
	fmt.Fprintf(w, "  create %s\n", hotreload.ConfigFile)
	if _, err := hotreload.EnsureConfig(output); err != nil {
		return err
	}

	fmt.Fprintf(w, "  create .gitignore\n")
	if err := writeTemplate(filepath.Join(output, ".gitignore"), projectGitignore, nil); err != nil {
		return err
	}

	return nil
}
