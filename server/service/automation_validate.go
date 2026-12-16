package service

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/server/internal/automations"
)

type automationValidateResponse struct {
	Valid           bool     `json:"valid"`
	AutomationCount int      `json:"automation_count,omitempty"`
	Automations     []string `json:"automations,omitempty"`
	Error           string   `json:"error,omitempty"`
}

// ServeValidateHTTP parses and validates a raw .gitslice/config.yaml,
// .gitslice/automations/*.yaml, or legacy .gitslice/automations.yaml body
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
	var (
		parsed   *automations.File
		parseErr error
	)
	if cfgPath := strings.TrimSpace(r.URL.Query().Get("path")); cfgPath != "" {
		f, problems, _, err := automations.ParseFilePartial(cfgPath, body)
		if err != nil {
			parseErr = err
		} else if len(problems) > 0 {
			parseErr = &automations.ParseError{Message: problems[0].Message}
		} else {
			parsed = f
		}
	} else {
		parsed, parseErr = automations.Parse(body)
		if parseErr != nil {
			if _, envErr := gitslicecfg.ParseUnifiedEnvelope(body); envErr == nil {
				if cfgFile, _, cfgErr := automations.ParseConfig(body); cfgErr == nil {
					parsed, parseErr = cfgFile, nil
				} else {
					parseErr = cfgErr
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if parseErr != nil {
		_ = json.NewEncoder(w).Encode(automationValidateResponse{
			Valid: false,
			Error: parseErr.Error(),
		})
		return
	}
	var names []string
	if parsed != nil {
		names = make([]string, 0, len(parsed.Automations))
		for name := range parsed.Automations {
			names = append(names, name)
		}
		sort.Strings(names)
	}
	_ = json.NewEncoder(w).Encode(automationValidateResponse{
		Valid:           true,
		AutomationCount: len(names),
		Automations:     names,
	})
}
