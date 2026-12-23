package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/charlesonunze/fw/cmd/fw/internal/generator"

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
				return errors.New("air not found in PATH")
			}

			if err := generator.EnsureAirConfig(cmd.OutOrStdout(), "."); err != nil {
				return err
			}

			// Air reads its own flags up to --, and passes what follows to
			// the app.
			airArgs := []string{"-c", generator.AirConfigFile}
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
