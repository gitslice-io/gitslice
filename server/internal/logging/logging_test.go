package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestJSONHandlerUsesCloudLoggingFields(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(New(&buf, Options{Format: FormatJSON, Level: slog.LevelInfo}))
	logger.Warn("grpc request failed", "request_id", "r1", "error", errors.New("boom"), slog.Group("g", "level", "nested"))

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("output is not one JSON object: %v\n%s", err, buf.String())
	}
	if got := entry["severity"]; got != "WARNING" {
		t.Fatalf("severity = %v, want WARNING", got)
	}
	if got := entry["message"]; got != "grpc request failed" {
		t.Fatalf("message = %v", got)
	}
	if _, ok := entry["time"]; !ok {
		t.Fatalf("missing time field: %v", entry)
	}
	if _, ok := entry["level"]; ok {
		t.Fatalf("level should be renamed to severity: %v", entry)
	}
	if got := entry["error"]; got != "boom" {
		t.Fatalf("error = %v, want boom", got)
	}
	group, _ := entry["g"].(map[string]any)
	if group["level"] != "nested" {
		t.Fatalf("nested keys must not be renamed: %v", entry["g"])
	}
}

func TestJSONHandlerFiltersBelowLevel(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(New(&buf, Options{Format: FormatJSON, Level: slog.LevelWarn}))
	logger.Info("dropped")
	if buf.Len() != 0 {
		t.Fatalf("info logged at warn level: %s", buf.String())
	}
}

func TestSeverity(t *testing.T) {
	cases := map[slog.Level]string{
		slog.LevelDebug:     "DEBUG",
		slog.LevelInfo:      "INFO",
		slog.LevelWarn:      "WARNING",
		slog.LevelError:     "ERROR",
		slog.LevelError + 4: "CRITICAL",
	}
	for level, want := range cases {
		if got := Severity(level); got != want {
			t.Errorf("Severity(%v) = %q, want %q", level, got, want)
		}
	}
}

func TestOptionsFromEnv(t *testing.T) {
	t.Setenv("GITSLICE_LOG_FORMAT", "JSON")
	t.Setenv("GITSLICE_LOG_LEVEL", "warn")
	opts, err := OptionsFromEnv()
	if err != nil || opts.Format != FormatJSON || opts.Level != slog.LevelWarn {
		t.Fatalf("OptionsFromEnv() = %+v, %v", opts, err)
	}

	t.Setenv("GITSLICE_LOG_FORMAT", "xml")
	if _, err := OptionsFromEnv(); err == nil || !strings.Contains(err.Error(), "GITSLICE_LOG_FORMAT") {
		t.Fatalf("want format error, got %v", err)
	}

	t.Setenv("GITSLICE_LOG_FORMAT", "")
	t.Setenv("GITSLICE_LOG_LEVEL", "loud")
	if _, err := OptionsFromEnv(); err == nil || !strings.Contains(err.Error(), "GITSLICE_LOG_LEVEL") {
		t.Fatalf("want level error, got %v", err)
	}
}
