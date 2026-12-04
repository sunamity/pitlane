// Command pitlane is the Pitlane CLI, server, machine agent, helper and MCP server in one binary.
package main

import (
	"os"

	"github.com/sunamity/pitlane/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
