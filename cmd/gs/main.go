// Command gs is the native Gitslice CLI for managing accounts, slices,
// workspaces, changesets, CI checks, automations, and self-updates.
//
// # Installation
//
//	go install gitslice.io/gitslice/cmd/gs@latest
//
// # Quick Start
//
//	gs auth login                      # authenticate with gitslice.io
//	gs init <account>:<slice> ./work   # check out a slice workspace (add --lazy for FUSE)
//	cd ./work
//	gs status                          # inspect local modifications
//	gs diff                            # review changes against the base snapshot
//	gs create -m "describe change"     # create a changeset from local edits
//	gs submit                          # wait for required checks and land
//	gs sync                            # advance workspace to the latest base commit
//
// # Command Groups
//
//   - Auth & accounts: auth, account, config, doctor
//   - Workspaces & files: init, sync, status, diff, log, blame, fs, mount, workspace
//   - Slices & tags: slice, tag, secret
//   - Changesets & stacks: create, modify, submit, cs, stack
//   - CI & automations: ci, auto, agent
//   - Maintenance: upgrade, skill, feedback, schema
//
// # Environment Variables
//
//   - GS_SERVER_ADDR: override the server gRPC address (default from ~/.gitslice/config.json)
//   - GS_TOKEN: authenticate requests with an explicit API token
//   - GS_WEB_URL: override the Gitslice web base URL (default https://gitslice.io)
//   - GS_NO_UPDATE_CHECK: set to 1 to disable background CLI/skill update checks
package main

import (
	"os"

	"gitslice.io/gitslice/internal/cli"
)

func main() {
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr))
}
