package runnerd

import (
	"bytes"
	"os"
	"strings"
	"sync"
)

const (
	AutomationRuntimeName = "automation"
	// EventsRuntimeName is an event-listener-only runner daemon (--events-only)
	// that multiplexes push events without executing CI checks.
	EventsRuntimeName = "events"
	// CIRuntimeName is the legacy alias for AutomationRuntimeName.
	CIRuntimeName = "ci"
)

// IsAutomationRuntime reports whether runtime is an automation runner daemon
// (canonical "automation" or legacy "ci").
func IsAutomationRuntime(runtime string) bool {
	return runtime == AutomationRuntimeName || runtime == CIRuntimeName
}

// IsEventsRuntime reports whether runtime is an events-only runner daemon.
func IsEventsRuntime(runtime string) bool {
	return runtime == EventsRuntimeName
}

// SanitizedRuntimeEnv strips sensitive Gitslice/host credentials from environ.
func SanitizedRuntimeEnv(environ []string) []string {
	allowGSToken := strings.EqualFold(strings.TrimSpace(os.Getenv("GS_AGENT_ALLOW_GS_TOKEN")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("GS_AGENT_ALLOW_GS_TOKEN")), "true")
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if IsSensitiveHostEnvKey(key, allowGSToken) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func IsSensitiveHostEnvKey(key string, allowGSToken bool) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "GS_TOKEN" {
		return !allowGSToken
	}
	switch upper {
	case "GS_SERVICE_PRIVATE_KEY",
		"GS_SERVICE_PRIVATE_KEY_FILE",
		"GITSLICE_TOKEN",
		"GITSLICE_API_TOKEN",
		"GITSLICE_RUNNER_TOKEN",
		"GITSLICE_SECRETS_KEY",
		"GITSLICE_DOORBELL_SECRET",
		"GITSLICE_TRIGGER_SECRET",
		"GITSLICE_WEBHOOK_SECRET",
		"GITSLICE_INTERNAL_TOKEN",
		"CLERK_SECRET_KEY",
		"DATABASE_URL":
		return true
	}
	return false
}

// SafeBuffer is a goroutine-safe bytes.Buffer for collecting stderr.
type SafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *SafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *SafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
