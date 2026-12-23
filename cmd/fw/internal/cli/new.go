package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/charlesonunze/fw/cmd/fw/internal/generator"

	"github.com/spf13/cobra"
)

func newProjectCommand() *cobra.Command {
	var modulePath, router, localFW string
	cmd := &cobra.Command{
		Use:     "new <project-name>",
		Aliases: []string{"n"},
		Short:   "Scaffold a new project",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			projectName := args[0]
			if modulePath == "" {
				var err error
				modulePath, err = promptModulePath(cmd, fmt.Sprintf("Go module path (e.g. github.com/you/%s): ", projectName))
				if err != nil {
					return err
				}
			}

			return generator.NewProject(cmd.OutOrStdout(), projectName, modulePath, router, localFW)
		},
	}
	cmd.Flags().StringVar(&modulePath, "module", "", "Go module path (e.g. github.com/you/myapp)")
	cmd.Flags().StringVar(&router, "router", generator.DefaultRouter, "HTTP router adapter: chi or gin")
	cmd.Flags().StringVar(&localFW, "local", "", "Path to local fw framework (adds replace directive in go.mod)")
	return cmd
}

// promptModulePath asks for a Go module path on the command's streams. The
// answer may end the input without a newline.
func promptModulePath(cmd *cobra.Command, prompt string) (string, error) {
	fmt.Fprint(cmd.OutOrStdout(), prompt)
	input, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	modulePath := strings.TrimSpace(input)
	if err != nil && (!errors.Is(err, io.EOF) || modulePath == "") {
		return "", fmt.Errorf("failed to read input: %w", err)
	}
	if modulePath == "" {
		return "", fmt.Errorf("module path is required")
	}
	return modulePath, nil
}
