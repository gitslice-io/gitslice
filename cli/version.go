package cli

import (
	"gitslice.io/gitslice/cli/internal/cmd/upgrade"
)

var (
	Version     = "dev"
	BuildCommit = ""
	BuildDate   = ""
	// ReleasePublicKey is an optional hex- or base64-encoded Ed25519 public key
	// compiled into release builds (overridable via GS_RELEASE_PUBLIC_KEY).
	ReleasePublicKey string
)

func cliVersionInfo() upgrade.VersionOutput {
	return upgrade.VersionInfo(Version, BuildCommit, BuildDate)
}
