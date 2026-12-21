package cli

import (
	"fmt"

	"github.com/charlesonunze/fw/cmd/fw/internal/generator"

	"github.com/spf13/cobra"
)

func newRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "fw",
		Short:   "A modular Go framework for monoliths and microservices",
		Version: generator.CLIVersion(),
	}
	cmd.SetVersionTemplate("fw {{ .Version }}\n")
	cmd.AddCommand(newProjectCommand(), newGenerateCommand(), newDecoupleCommand(), newDevCommand(), newVersionCommand())
	return cmd
}

func newVersionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the CLI's version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "fw %s\n", generator.CLIVersion())
		},
	}
}

// Execute runs the root command.
func Execute() error {
	return newRootCommand().Execute()
}
