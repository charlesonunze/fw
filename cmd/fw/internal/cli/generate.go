package cli

import (
	"fmt"

	"github.com/charlesonunze/fw/cmd/fw/internal/generator"

	"github.com/spf13/cobra"
)

func newGenerateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "gen",
		Aliases: []string{"generate", "g"},
		Short:   "Generate code (modules, services, protos, etc.)",
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			generator.WarnAboutOtherRelease(cmd.ErrOrStderr(), ".")
		},
	}
	cmd.AddCommand(newModuleCommand(), newServiceCommand(), newTransportCommand(), newProtoCommand())
	return cmd
}

func newModuleCommand() *cobra.Command {
	var config generator.ModuleConfig
	cmd := &cobra.Command{
		Use:     "module <name>",
		Aliases: []string{"mod", "m"},
		Short:   "Generate a flat, self-contained module with consistently prefixed files",
		Long: `Generate a flat, self-contained module with consistently prefixed files.

Name it with lowercase words separated by hyphens. order-item gives package
orderitem, type OrderItem, route /order-item and const Name "order-item".

Supported transports are http, grpc, and none. HTTP is the default. Add
another transport later with 'fw gen transport'.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			modPath, err := generator.DetectModulePath(".")
			if err != nil {
				return fmt.Errorf("could not detect Go module path: %w\nAre you in a project root with go.mod?", err)
			}
			return generator.NewModule(cmd.OutOrStdout(), args[0], modPath, config)
		},
	}
	cmd.Flags().StringVar(&config.Router, "router", "", "HTTP router: chi or gin (defaults to .fw.json)")
	cmd.Flags().StringVar(&config.Transport, "transport", generator.ModuleTransportHTTP, "Module transport: http, grpc, or none")
	return cmd
}

func newServiceCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "service <name>",
		Aliases: []string{"svc", "s"},
		Short:   "Generate a standalone application service",
		Long: `Generate a standalone application service.

Name it with lowercase words separated by hyphens. rate-limiter gives package
ratelimiter and the service name "rate-limiter".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			modPath, err := generator.DetectModulePath(".")
			if err != nil {
				return fmt.Errorf("could not detect Go module path: %w\nAre you in a project root with go.mod?", err)
			}
			return generator.NewService(cmd.OutOrStdout(), args[0], modPath)
		},
	}
}

func newTransportCommand() *cobra.Command {
	var config generator.ModuleConfig
	cmd := &cobra.Command{
		Use:     "transport <module>",
		Aliases: []string{"t"},
		Short:   "Add an HTTP or gRPC transport to an existing module",
		Long: `Add an HTTP or gRPC transport to an existing module.

--transport http writes <package>_http.go for the project's router.
--transport grpc writes proto/<package>/v1/<package>.proto, its Go code and
<package>_grpc.go.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			modPath, err := generator.DetectModulePath(".")
			if err != nil {
				return fmt.Errorf("could not detect Go module path: %w\nAre you in a project root with go.mod?", err)
			}
			return generator.AddTransport(cmd.OutOrStdout(), args[0], modPath, config)
		},
	}
	cmd.Flags().StringVar(&config.Transport, "transport", "", "Transport to add: http or grpc")
	cmd.Flags().StringVar(&config.Router, "router", "", "HTTP router: chi or gin (defaults to .fw.json)")
	_ = cmd.MarkFlagRequired("transport")
	return cmd
}

func newProtoCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "proto [module]",
		Aliases: []string{"p"},
		Short:   "Scaffold a .proto file for a module and generate Go code via protoc",
		Long: `With a module name: creates proto/<package>/v1/<package>.proto, where buf
expects it, and generates its Go code in the module's pb directory.
Without arguments: regenerates Go code for every .proto file under proto/
whose go_package is in this project, where its go_package says.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			modPath, err := generator.DetectModulePath(".")
			if err != nil {
				return fmt.Errorf("could not detect Go module path: %w\nAre you in a project root with go.mod?", err)
			}
			if len(args) == 0 {
				return generator.GenerateProto(cmd.OutOrStdout(), modPath)
			}
			return generator.NewProto(cmd.OutOrStdout(), args[0], modPath)
		},
	}
}
