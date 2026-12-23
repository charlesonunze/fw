package cli

import (
	"fmt"
	"os"

	"github.com/charlesonunze/fw/cmd/fw/internal/generator"

	"github.com/spf13/cobra"
)

func newRootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fw",
		Short: "A modular Go framework for monoliths and microservices",
		Long: `A modular Go framework for monoliths and microservices

-n, -g and -d are short for new, gen and dec, as in 'fw -g module user'.`,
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

// projectModulePath returns the Go module path of the project in the current
// directory.
func projectModulePath() (string, error) {
	modPath, err := generator.DetectModulePath(".")
	if err != nil {
		return "", fmt.Errorf("could not detect Go module path: %w\nAre you in a project root with go.mod?", err)
	}
	return modPath, nil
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
	cmd := newRootCommand()
	cmd.SetArgs(expandLetter(cmd, os.Args[1:]))
	return cmd.Execute()
}

// expandLetter lets a command's one-letter alias be written like a flag, so
// 'fw -g module user' runs 'fw gen module user'. Cobra would take -g for a
// flag that doesn't exist.
func expandLetter(root *cobra.Command, args []string) []string {
	if len(args) == 0 || len(args[0]) != 2 || args[0][0] != '-' {
		return args
	}
	for _, cmd := range root.Commands() {
		if cmd.HasAlias(args[0][1:]) {
			return append([]string{cmd.Name()}, args[1:]...)
		}
	}
	return args
}
