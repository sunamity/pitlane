// Command helperbin stands in for the linux `pitlane` binary of the base image in the agent's
// integration test: it only knows `pitlane helper …`.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/sunamity/pitlane/internal/helper"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "helper" {
		fmt.Fprintln(os.Stderr, "usage: pitlane helper haves|checkout …")
		os.Exit(2)
	}
	if err := helper.Main(context.Background(), os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "pitlane helper:", err)
		os.Exit(1)
	}
}
