package server

import "gitslice.io/gitslice/server/internal/logging"

// SetupLogging installs the process-wide slog handler selected by
// GITSLICE_LOG_FORMAT ("text" default, or "json" with Cloud Logging field
// names) and GITSLICE_LOG_LEVEL. An invalid setting falls back to text logs
// and is returned so the caller can report it.
func SetupLogging() error {
	return logging.Setup()
}
