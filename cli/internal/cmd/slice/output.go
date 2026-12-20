package slice

import (
	"context"
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type GitImportOutput struct {
	ImportID            string `json:"import_id,omitempty"`
	Source              string `json:"source,omitempty"`
	MountPath           string `json:"mount_path,omitempty"`
	AuthoringSlice      string `json:"authoring_slice,omitempty"`
	Mode                string `json:"mode,omitempty"`
	Status              string `json:"status,omitempty"`
	ImportedCount       int64  `json:"imported_count,omitempty"`
	TotalCommits        int64  `json:"total_commits,omitempty"`
	LastGitCommitID     string `json:"last_git_commit_id,omitempty"`
	FinalNativeCommitID string `json:"final_native_commit_id,omitempty"`
}

type Output struct {
	ID                     string           `json:"id"`
	Ref                    string           `json:"ref"`
	Account                string           `json:"account"`
	Slice                  string           `json:"slice"`
	Version                int64            `json:"version"`
	Visibility             string           `json:"visibility"`
	CIDaemonID             string           `json:"ci_daemon_id,omitempty"`
	CIDaemonName           string           `json:"ci_daemon_name,omitempty"`
	CIDaemonIDs            []string         `json:"ci_daemon_ids,omitempty"`
	CIDaemonNames          []string         `json:"ci_daemon_names,omitempty"`
	IncludedPaths          []string         `json:"included_paths"`
	RequiredApprovals      int32            `json:"required_approvals"`
	RequiredHumanApprovals int32            `json:"required_human_approvals"`
	Approvers              string           `json:"approvers,omitempty"`
	DefinitionHash         string           `json:"definition_hash"`
	Archived               bool             `json:"archived,omitempty"`
	Description            string           `json:"description,omitempty"`
	MergeOnSubmit          bool             `json:"merge_on_submit"`
	FormerNames            []string         `json:"former_names,omitempty"`
	WebURL                 string           `json:"web_url,omitempty"`
	GitImport              *GitImportOutput `json:"git_import,omitempty"`
}

type DefinitionVersionOutput struct {
	SliceID                string   `json:"slice_id"`
	Version                int64    `json:"version"`
	DefinitionHash         string   `json:"definition_hash"`
	Visibility             string   `json:"visibility"`
	IncludedPaths          []string `json:"included_paths"`
	RequiredApprovals      int32    `json:"required_approvals"`
	RequiredHumanApprovals int32    `json:"required_human_approvals"`
	Approvers              string   `json:"approvers,omitempty"`
	CreatedBy              string   `json:"created_by"`
	CreatedAt              string   `json:"created_at"`
}

func defaultSliceIncludedPaths(ref *corev1.SliceRef) []string {
	if ref != nil && ref.Slice == "home" {
		return []string{"/" + ref.Account}
	}
	return []string{"/" + ref.Account + "/" + ref.Slice}
}

func expandSliceIncludedPaths(values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, value := range values {
		parts := strings.Split(value, ",")
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, clibase.UserError("invalid_include", "included path is required", "Pass each included path as --include //account/path, or separate multiple paths with commas.")
			}
			if model.IsDepotPath(part) {
				normalized, err := model.NormalizeDepotPrefix(part)
				if err != nil {
					return nil, clibase.UserError("invalid_include", err.Error(), "Pass each included path as --include //account/path, or separate multiple paths with commas.")
				}
				part = normalized
			}
			out = append(out, part)
		}
	}
	return out, nil
}

// WriteText renders human-readable metadata for a slice.
func WriteText(w io.Writer, sl *corev1.Slice) error {
	return WriteOutputText(w, ToOutput(sl))
}

// WriteOutputText renders human-readable metadata for a prepared slice Output,
// including optional Git import provenance when present.
func WriteOutputText(w io.Writer, out Output) error {
	fmt.Fprintf(w, "ref: %s\n", out.Ref)
	fmt.Fprintf(w, "id: %s\n", out.ID)
	fmt.Fprintf(w, "version: %d\n", out.Version)
	fmt.Fprintf(w, "visibility: %s\n", out.Visibility)
	if out.Description != "" {
		fmt.Fprintf(w, "description: %s\n", strings.ReplaceAll(out.Description, "\n", "\n  "))
	}
	if out.Archived {
		fmt.Fprintln(w, "archived: yes (read-only; gs slice unarchive restores it)")
	}
	if len(out.FormerNames) > 0 {
		fmt.Fprintf(w, "former_names: %s\n", strings.Join(out.FormerNames, ", "))
	}
	if out.CIDaemonID != "" {
		fmt.Fprintf(w, "ci_daemon_id: %s\n", out.CIDaemonID)
		if out.CIDaemonName != "" {
			fmt.Fprintf(w, "ci_daemon: %s\n", out.CIDaemonName)
		}
	} else {
		fmt.Fprintln(w, "ci_daemon_id: none")
	}
	if len(out.CIDaemonIDs) > 1 {
		// The pool (design/32 layer 3): runs go to the first one online.
		members := make([]string, len(out.CIDaemonIDs))
		for i, id := range out.CIDaemonIDs {
			members[i] = id
			if i < len(out.CIDaemonNames) && out.CIDaemonNames[i] != "" && out.CIDaemonNames[i] != id {
				members[i] = out.CIDaemonNames[i] + " (" + id + ")"
			}
		}
		fmt.Fprintf(w, "ci_daemons: %s\n", strings.Join(members, ", "))
	}
	fmt.Fprintf(w, "required_approvals: %d\n", out.RequiredApprovals)
	fmt.Fprintf(w, "required_human_approvals: %d\n", out.RequiredHumanApprovals)
	if out.Approvers != "" {
		fmt.Fprintf(w, "approvers: %s\n", out.Approvers)
	}
	if out.MergeOnSubmit {
		fmt.Fprintln(w, "merge_on_submit: on (a stale changeset is merged onto the latest base at submit)")
	} else {
		fmt.Fprintln(w, "merge_on_submit: off")
	}
	fmt.Fprintf(w, "definition_hash: %s\n", out.DefinitionHash)
	if out.GitImport != nil {
		fmt.Fprintf(w, "git_import: %s\n", formatGitImportProvenance(out.GitImport))
	}
	fmt.Fprintln(w, "included_paths:")
	for _, p := range out.IncludedPaths {
		fmt.Fprintf(w, "  %s\n", clibase.FormatDepotPath(p))
	}
	return nil
}

func gitImportStatusToOutput(status *corev1.GetGitImportStatusResponse) *GitImportOutput {
	if status == nil || !status.GetFound() {
		return nil
	}
	out := &GitImportOutput{
		ImportID:            status.GetImportId(),
		Source:              strings.TrimSpace(status.GetSource()),
		MountPath:           strings.TrimSpace(status.GetMountPath()),
		Mode:                strings.TrimSpace(status.GetMode()),
		Status:              strings.TrimSpace(status.GetStatus()),
		ImportedCount:       status.GetImportedCount(),
		TotalCommits:        status.GetTotalCommits(),
		LastGitCommitID:     strings.TrimSpace(status.GetLastGitCommitId()),
		FinalNativeCommitID: strings.TrimSpace(status.GetFinalNativeCommitId()),
	}
	if status.GetAuthoringSlice() != nil && status.GetAuthoringSlice().GetAccount() != "" && status.GetAuthoringSlice().GetSlice() != "" {
		out.AuthoringSlice = clibase.SliceRefLabel(status.GetAuthoringSlice())
	}
	return out
}

func formatGitImportProvenance(g *GitImportOutput) string {
	if g == nil {
		return ""
	}
	source := strings.TrimSpace(g.Source)
	if source == "" {
		source = "unknown"
	}
	sha := clibase.ShortID(strings.TrimSpace(g.LastGitCommitID))
	count := g.ImportedCount
	if count == 0 && g.TotalCommits > 0 {
		count = g.TotalCommits
	}
	var details []string
	if mode := strings.TrimSpace(g.Mode); mode != "" {
		details = append(details, mode)
	}
	if count > 0 {
		details = append(details, fmt.Sprintf("%d commits", count))
	}
	head := source
	if sha != "" {
		head += " @ " + sha
	}
	if len(details) > 0 {
		return fmt.Sprintf("%s (%s)", head, strings.Join(details, ", "))
	}
	return head
}

// ToOutput converts a protobuf Slice into its JSON/schema output struct.
func ToOutput(sl *corev1.Slice) Output {
	if sl == nil {
		return Output{}
	}
	out := Output{
		ID:             sl.Id,
		DefinitionHash: sl.DefinitionHash,
		CIDaemonID:     sl.CiDaemonId,
		CIDaemonName:   sl.CiDaemonName,
		CIDaemonIDs:    append([]string(nil), sl.CiDaemonIds...),
		CIDaemonNames:  append([]string(nil), sl.CiDaemonNames...),
		Archived:       sl.Archived,
		Description:    sl.Description,
		MergeOnSubmit:  sl.MergeOnSubmit,
		FormerNames:    append([]string(nil), sl.FormerNames...),
		WebURL:         clibase.WebSliceResourceURL(sl.Ref),
	}
	if sl.Ref != nil {
		out.Account = sl.Ref.Account
		out.Slice = sl.Ref.Slice
		out.Ref = clibase.SliceRefLabel(sl.Ref)
	}
	if sl.Definition != nil {
		out.Version = sl.Definition.Version
		out.Visibility = sl.Definition.Visibility
		out.IncludedPaths = append([]string{}, sl.Definition.IncludedPaths...)
		out.RequiredApprovals = sl.Definition.RequiredApprovals
		out.RequiredHumanApprovals = sl.Definition.RequiredHumanApprovals
		out.Approvers = sl.Definition.Approvers
	}
	return out
}

// DefinitionVersionToOutput converts a protobuf SliceDefinitionVersion into its JSON output struct.
func DefinitionVersionToOutput(version *corev1.SliceDefinitionVersion) DefinitionVersionOutput {
	if version == nil {
		return DefinitionVersionOutput{}
	}
	return DefinitionVersionOutput{
		SliceID:                version.SliceId,
		Version:                version.Version,
		DefinitionHash:         version.DefinitionHash,
		Visibility:             version.Visibility,
		IncludedPaths:          append([]string{}, version.IncludedPaths...),
		RequiredApprovals:      version.RequiredApprovals,
		RequiredHumanApprovals: version.RequiredHumanApprovals,
		Approvers:              version.Approvers,
		CreatedBy:              version.CreatedBy,
		CreatedAt:              version.CreatedAt,
	}
}

// ListAll reads every page of an account's non-archived slices.
func ListAll(ctx context.Context, client corev1.SliceServiceClient, account string) ([]*corev1.Slice, error) {
	return ListAllIncluding(ctx, client, account, false)
}

// ListAllIncluding lists an account's slices; archived ones only when
// includeArchived is set.
func ListAllIncluding(ctx context.Context, client corev1.SliceServiceClient, account string, includeArchived bool) ([]*corev1.Slice, error) {
	var all []*corev1.Slice
	cursor := ""
	for {
		page, err := client.ListSlices(ctx, &corev1.ListSlicesRequest{Account: account, Cursor: cursor, PageSize: 100, IncludeArchived: includeArchived})
		if err != nil {
			return nil, err
		}
		all = append(all, page.GetSlices()...)
		if page.GetNextCursor() == "" {
			return all, nil
		}
		cursor = page.GetNextCursor()
	}
}

// parseOnOff reads an on/off flag value.
func parseOnOff(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "true", "yes", "1":
		return true, nil
	case "off", "false", "no", "0":
		return false, nil
	}
	return false, fmt.Errorf("not on or off: %q", value)
}
