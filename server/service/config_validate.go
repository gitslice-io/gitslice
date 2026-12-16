package service

import (
	"errors"
	"io"
	"net/http"

	"gitslice.io/gitslice/contracts/configvalidate"
	configv1 "gitslice.io/gitslice/proto/config/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

const maxConfigValidateBytes = 4 << 20

// ServeConfigValidateHTTP validates one or more .gitslice/config.yaml,
// .gitslice/automations/*.yaml, or legacy .gitslice/*.yaml files against this
// server's canonical config schemas and cross-file rules.
func (s *AutomationService) ServeConfigValidateHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if _, err := requireSubject(r.Context()); err != nil {
		writeArchiveError(w, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfigValidateBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body exceeds maximum config validation payload size", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	var req configv1.ValidateConfigRequest
	if err := protojson.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid validate config request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.GetFiles()) == 0 {
		http.Error(w, "files must not be empty", http.StatusBadRequest)
		return
	}

	resp := configvalidate.ValidateRequest(&req, false)
	encoded, err := (protojson.MarshalOptions{
		UseProtoNames:   true,
		EmitUnpopulated: false,
	}).Marshal(resp)
	if err != nil {
		http.Error(w, "failed to encode validation response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(encoded)
}
