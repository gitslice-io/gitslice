// Command gs is the native Gitslice CLI for managing accounts, slices,
// workspaces, changesets, CI checks, automations, and self-updates.
//
// Install with:
//
//	go install gitslice.io/gitslice/cmd/gs@latest
package main

import (
	"os"

	"gitslice.io/gitslice/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr))
}
