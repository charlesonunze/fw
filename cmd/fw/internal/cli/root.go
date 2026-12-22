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
	silenceUsageAtRun(cmd)
	return cmd
}

// silenceUsageAtRun makes cmd and its subcommands print their usage only
// for errors in their flags and arguments. Cobra reports those before RunE
// runs, so RunE silences the usage for the errors it returns.
func silenceUsageAtRun(cmd *cobra.Command) {
	if run := cmd.RunE; run != nil {
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			return run(cmd, args)
		}
	}
	for _, child := range cmd.Commands() {
		silenceUsageAtRun(child)
	}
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
