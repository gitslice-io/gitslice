package service

import (
	"encoding/json"
	"net/http"
	"path"
	"strings"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/server/authctx"
)

const maxConfigValidateRequestBytes = 2 << 20

type configValidateRequest struct {
	Account string `json:"account"`
	Folder  string `json:"folder"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

type configValidateIssue struct {
	File    string `json:"file"`
	Name    string `json:"name,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// ServeConfigValidateHTTP handles POST /v1/config/validate, validating v2
// .gitslice/config.yaml, .gitslice/workflows/*.yaml, and kind: template files
// against the authoritative contracts/workflowspec compiler.
func (s *WorkflowService) ServeConfigValidateHTTP(w http.ResponseWriter, r *http.Request) {
	if _, ok := authctx.SubjectID(r.Context()); !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req configValidateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConfigValidateRequestBytes)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON request body", http.StatusBadRequest)
		return
	}
	filePath := strings.TrimSpace(req.Path)
	folder := strings.TrimSpace(req.Folder)
	account := strings.TrimSpace(req.Account)
	if folder == "" && account != "" {
		folder = "/" + strings.Trim(account, "/")
	}
	if account == "" && strings.HasPrefix(folder, "/") {
		account = strings.Split(strings.Trim(folder, "/"), "/")[0]
	}
	if account == "" {
		account = "acme"
	}
	if folder == "" {
		folder = "/" + account
	}

	var issues []configValidateIssue
	data := []byte(req.Content)
	base := path.Base(filePath)
	switch {
	case strings.Contains(filePath, "/.gitslice/automations/"):
		issues = append(issues, configValidateIssue{
			File:    filePath,
			Code:    "legacy_automations_dir",
			Message: ".gitslice/automations/ is retired in v2; move workflow definitions to .gitslice/workflows/*.yaml",
		})
	case strings.HasSuffix(filePath, "/.gitslice/config.yaml") || base == "config.yaml":
		_, _, _, probs, err := workflowspec.CompileConfig(account, folder, firstNonEmptyString(filePath, folder+"/.gitslice/config.yaml"), data)
		if err != nil {
			issues = append(issues, configValidateIssue{File: filePath, Code: "config_invalid", Message: err.Error()})
		}
		for _, p := range probs {
			issues = append(issues, configValidateIssue{File: p.File, Name: p.Name, Code: p.Code, Message: p.Message})
		}
	case strings.Contains(filePath, "/.gitslice/workflows/") || strings.HasSuffix(filePath, ".yaml") || strings.HasSuffix(filePath, ".yml"):
		if strings.Contains(req.Content, "kind: template") {
			if _, err := workflowspec.ParseTemplate(data); err != nil {
				issues = append(issues, configValidateIssue{File: filePath, Code: "template_invalid", Message: err.Error()})
			}
		} else {
			localName := strings.TrimSuffix(strings.TrimSuffix(base, ".yaml"), ".yml")
			if localName == "" || localName == "." || localName == "/" {
				localName = "workflow"
			}
			if _, err := workflowspec.CompileWorkflowFile(account, folder, firstNonEmptyString(filePath, folder+"/.gitslice/workflows/"+localName+".yaml"), localName, data, nil, nil); err != nil {
				issues = append(issues, configValidateIssue{File: filePath, Name: localName, Code: "workflow_invalid", Message: err.Error()})
			}
		}
	default:
		issues = append(issues, configValidateIssue{File: filePath, Code: "unsupported_file", Message: "unsupported config file path"})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"valid":  len(issues) == 0,
		"issues": issues,
	})
}
