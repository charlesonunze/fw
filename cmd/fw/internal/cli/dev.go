package cli

import (
	"fmt"
	"os"
	"os/exec"

	"github.com/charlesonunze/fw/cmd/fw/internal/hotreload"

	"github.com/spf13/cobra"
)

// airRelease is the Air release that fw dev's install hint names, so every
// machine that follows it gets the same one.
const airRelease = "github.com/air-verse/air@v1.68.0"

func newDevCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "dev [-- application arguments]",
		Short: "Run the app with hot reload (requires air)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := os.Stat("go.mod"); err != nil {
				return fmt.Errorf("fw dev must run from a project root containing go.mod: %w", err)
			}

			airPath, err := exec.LookPath("air")
			if err != nil {
				cmd.PrintErrln("air is not installed. Install it with:")
				cmd.PrintErrln()
				cmd.PrintErrln("  go install " + airRelease)
				cmd.PrintErrln()
				return fmt.Errorf("air not found in PATH")
			}

			created, err := hotreload.EnsureConfig(".")
			if err != nil {
				return err
			}
			if created {
				cmd.Printf("  create %s\n", hotreload.ConfigFile)
			}

			// Air reads its own flags up to --, and passes what follows to
			// the app.
			airArgs := []string{"-c", hotreload.ConfigFile}
			if len(args) > 0 {
				airArgs = append(append(airArgs, "--"), args...)
			}
			airCmd := exec.CommandContext(cmd.Context(), airPath, airArgs...)
			airCmd.Stdin = cmd.InOrStdin()
			airCmd.Stdout = cmd.OutOrStdout()
			airCmd.Stderr = cmd.ErrOrStderr()
			if err := airCmd.Run(); err != nil {
				return fmt.Errorf("run Air: %w", err)
			}

			return nil
		},
	}
}
