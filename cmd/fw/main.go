// The fw command creates fw projects and generates code in them.
//
// Install it with:
//
//	go install github.com/charlesonunze/fw/cmd/fw@latest
//
// Its commands are:
//
//	fw new <project>                 create a project
//	fw generate module <name>        add a module
//	fw generate service <name>       add an application service
//	fw generate transport <module>   add HTTP or gRPC to a module
//	fw generate proto [module]       add a proto file, or regenerate Go code
//	fw dev                           run the app, and restart it on changes
//	fw decouple <module>             copy a module into a project of its own
//	fw version                       print the CLI's version
//
// Run a command with --help to see its flags.
package main

import (
	"os"

	"github.com/charlesonunze/fw/cmd/fw/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		os.Exit(1)
	}
}
