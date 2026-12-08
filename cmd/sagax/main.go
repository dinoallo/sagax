// Command sagax is the local discovery and session-isolation CLI.
package main

import (
	"context"
	"os"

	"github.com/dinoallo/sagax/internal/cli"
)

func main() {
	os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
