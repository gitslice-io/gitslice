package account

import (
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type chooseUsernameOutput struct {
	SubjectID string `json:"subject_id"`
	Account   string `json:"account"`
}

type ciRunnerDetail struct {
	ID                    string   `json:"id"`
	Name                  string   `json:"name,omitempty"`
	Status                string   `json:"status,omitempty"`
	Runtime               string   `json:"runtime,omitempty"`
	Version               string   `json:"version,omitempty"`
	Spec                  string   `json:"spec,omitempty"`
	OS                    string   `json:"os,omitempty"`
	Arch                  string   `json:"arch,omitempty"`
	OSVersion             string   `json:"os_version,omitempty"`
	CPUCores              int32    `json:"cpu_cores,omitempty"`
	MemoryBytes           int64    `json:"memory_bytes,omitempty"`
	DiskFreeBytes         int64    `json:"disk_free_bytes,omitempty"`
	ContainerRuntimes     []string `json:"container_runtimes,omitempty"`
	Labels                []string `json:"labels,omitempty"`
	CheckCacheMaxBytes    *int64   `json:"check_cache_max_bytes,omitempty"`
	CheckCacheUsedBytes   *int64   `json:"check_cache_used_bytes,omitempty"`
	BuilderCacheMaxBytes  *int64   `json:"builder_cache_max_bytes,omitempty"`
	BuilderCacheUsedBytes *int64   `json:"builder_cache_used_bytes,omitempty"`
}

type ciRunnersOutput struct {
	Account     string           `json:"account"`
	DaemonIDs   []string         `json:"daemon_ids"`
	DaemonNames []string         `json:"daemon_names"`
	Runners     []ciRunnerDetail `json:"runners,omitempty"`
}

func printCIRunners(w io.Writer, out ciRunnersOutput) error {
	if len(out.DaemonIDs) == 0 {
		fmt.Fprintf(w, "no runners configured for %s\n", out.Account)
		return nil
	}
	fmt.Fprintf(w, "account: %s\n", out.Account)
	for i, id := range out.DaemonIDs {
		name := ""
		if i < len(out.DaemonNames) {
			name = out.DaemonNames[i]
		}
		var detail *ciRunnerDetail
		if i < len(out.Runners) {
			detail = &out.Runners[i]
		}
		var extras []string
		if detail != nil {
			if detail.Status != "" {
				extras = append(extras, "["+detail.Status+"]")
			}
			if detail.Version != "" {
				extras = append(extras, "v"+strings.TrimPrefix(detail.Version, "v"))
			}
			if detail.Spec != "" {
				extras = append(extras, detail.Spec)
			}
			if len(detail.Labels) > 0 {
				extras = append(extras, "labels: "+strings.Join(detail.Labels, ", "))
			}
		}
		suffix := ""
		if len(extras) > 0 {
			suffix = "  " + strings.Join(extras, " · ")
		}
		if name != "" && name != id {
			fmt.Fprintf(w, "  %d. %s (%s)%s\n", i+1, name, id, suffix)
		} else {
			fmt.Fprintf(w, "  %d. %s%s\n", i+1, id, suffix)
		}
	}
	return nil
}

type invitationOutput struct {
	Account   string `json:"account"`
	Username  string `json:"username"`
	Role      string `json:"role"`
	InvitedBy string `json:"invited_by,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

func invitationFromProto(i *corev1.AccountInvitation) invitationOutput {
	return invitationOutput{Account: i.GetAccount(), Username: i.GetUsername(), Role: i.GetRole(), InvitedBy: i.GetInvitedBy(), CreatedAt: i.GetCreatedAt()}
}

type profileOutput struct {
	Account     string `json:"account"`
	Kind        string `json:"kind"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
	Website     string `json:"website,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
}

func profileFromProto(p *corev1.AccountProfile) profileOutput {
	return profileOutput{Account: p.GetAccount(), Kind: p.GetKind(), DisplayName: p.GetDisplayName(), Description: p.GetDescription(), Website: p.GetWebsite(), CreatedAt: p.GetCreatedAt()}
}

func writeProfile(app clibase.App, opts clibase.Options, p profileOutput) error {
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, p)
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "%s (%s)\n", p.Account, p.Kind)
	for _, field := range [][2]string{{"name", p.DisplayName}, {"description", p.Description}, {"website", p.Website}, {"created", p.CreatedAt}} {
		if field[1] != "" {
			fmt.Fprintf(app.Stdout(), "%s: %s\n", field[0], field[1])
		}
	}
	return nil
}
