package service

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"

	"gitslice.io/gitslice/server/internal/automations"
)

type automationValidateResponse struct {
	Valid           bool     `json:"valid"`
	AutomationCount int      `json:"automation_count,omitempty"`
	Automations     []string `json:"automations,omitempty"`
	Error           string   `json:"error,omitempty"`
}

// ServeValidateHTTP parses and validates a raw .gitslice/automations.yaml body
// against this server's exact automation schema, allowing `gs automation validate`
// to catch version/schema mismatches before a changeset lands.
func (s *AutomationService) ServeValidateHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if _, err := requireSubject(r.Context()); err != nil {
		writeArchiveError(w, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAutomationFileBytes))
	if err != nil {
		http.Error(w, "request body exceeds maximum automation file size", http.StatusRequestEntityTooLarge)
		return
	}
	parsed, parseErr := automations.Parse(body)
	w.Header().Set("Content-Type", "application/json")
	if parseErr != nil {
		_ = json.NewEncoder(w).Encode(automationValidateResponse{
			Valid: false,
			Error: parseErr.Error(),
		})
		return
	}
	names := make([]string, 0, len(parsed.Automations))
	for name := range parsed.Automations {
		names = append(names, name)
	}
	sort.Strings(names)
	_ = json.NewEncoder(w).Encode(automationValidateResponse{
		Valid:           true,
		AutomationCount: len(names),
		Automations:     names,
	})
}
