// Package logging configures the process-wide slog default handler.
//
// Two output formats are supported, selected by GITSLICE_LOG_FORMAT:
//
//   - "text" (default): slog's human-readable key=value handler on stderr.
//   - "json": one JSON object per line on stdout, using the field names
//     Google Cloud Logging recognizes for structured payloads ("severity",
//     "message", "time"). journald captures the line and
//     ops/vm/monitoring/vm-logs.py (gitslice:ops slice) forwards WARNING and above to Cloud
//     Logging.
//
// GITSLICE_LOG_LEVEL sets the minimum level: debug, info (default), warn or
// error.
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Format names accepted in GITSLICE_LOG_FORMAT.
const (
	FormatText = "text"
	FormatJSON = "json"
)

// Options selects the handler built by [New].
type Options struct {
	Format string
	Level  slog.Level
}

// OptionsFromEnv reads GITSLICE_LOG_FORMAT and GITSLICE_LOG_LEVEL.
func OptionsFromEnv() (Options, error) {
	opts := Options{Format: FormatText, Level: slog.LevelInfo}
	switch f := strings.ToLower(strings.TrimSpace(os.Getenv("GITSLICE_LOG_FORMAT"))); f {
	case "", FormatText:
	case FormatJSON:
		opts.Format = FormatJSON
	default:
		return opts, fmt.Errorf("GITSLICE_LOG_FORMAT=%q: want %q or %q", f, FormatText, FormatJSON)
	}
	if raw := strings.TrimSpace(os.Getenv("GITSLICE_LOG_LEVEL")); raw != "" {
		if err := opts.Level.UnmarshalText([]byte(raw)); err != nil {
			return opts, fmt.Errorf("GITSLICE_LOG_LEVEL=%q: %w", raw, err)
		}
	}
	return opts, nil
}

// New builds a handler writing to w with the given options.
func New(w io.Writer, opts Options) slog.Handler {
	if opts.Format == FormatJSON {
		return slog.NewJSONHandler(w, &slog.HandlerOptions{
			Level:       opts.Level,
			ReplaceAttr: cloudLoggingAttr,
		})
	}
	return slog.NewTextHandler(w, &slog.HandlerOptions{Level: opts.Level})
}

// Setup installs the handler selected by the environment as the slog
// default. JSON goes to stdout and text to stderr. An invalid setting falls
// back to the text handler and is reported through the returned error so
// the caller can log it.
func Setup() error {
	opts, err := OptionsFromEnv()
	var out io.Writer = os.Stderr
	if opts.Format == FormatJSON {
		out = os.Stdout
	}
	slog.SetDefault(slog.New(New(out, opts)))
	return err
}

// cloudLoggingAttr renames slog's built-in top-level keys to the names Cloud
// Logging maps onto LogEntry fields.
func cloudLoggingAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) != 0 {
		return a
	}
	switch a.Key {
	case slog.LevelKey:
		level, _ := a.Value.Any().(slog.Level)
		return slog.String("severity", Severity(level))
	case slog.MessageKey:
		a.Key = "message"
	}
	return a
}

// Severity maps a slog level to a Cloud Logging LogSeverity name.
func Severity(level slog.Level) string {
	switch {
	case level < slog.LevelInfo:
		return "DEBUG"
	case level < slog.LevelWarn:
		return "INFO"
	case level < slog.LevelError:
		return "WARNING"
	case level < slog.LevelError+4:
		return "ERROR"
	default:
		return "CRITICAL"
	}
}
