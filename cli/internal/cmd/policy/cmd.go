package policy

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
)

type WorkflowInputOutput struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
}

type WorkflowManualOutput struct {
	Roles        []string `json:"roles,omitempty"`
	RequireHuman bool     `json:"require_human,omitempty"`
	Confirm      string   `json:"confirm,omitempty"`
}

type WorkflowBashOutput struct {
	Runtime    string   `json:"runtime,omitempty"`
	Size       string   `json:"size,omitempty"`
	Checkout   string   `json:"checkout,omitempty"`
	Script     string   `json:"script,omitempty"`
	WorkingDir string   `json:"working_dir,omitempty"`
	Include    []string `json:"include,omitempty"`
	Image      string   `json:"image,omitempty"`
	HostExec   bool     `json:"host_exec,omitempty"`
}

type WorkflowUsesOutput struct {
	Ref  string            `json:"ref"`
	With map[string]string `json:"with,omitempty"`
}

type WorkflowStepOutput struct {
	ID        string              `json:"id,omitempty"`
	Name      string              `json:"name,omitempty"`
	Condition string              `json:"if,omitempty"`
	Action    string              `json:"action"`
	Uses      *WorkflowUsesOutput `json:"uses,omitempty"`
	Bash      *WorkflowBashOutput `json:"bash,omitempty"`
	Worker    string              `json:"worker,omitempty"`
	URL       string              `json:"url,omitempty"`
	Checks    []string            `json:"checks,omitempty"`
}

type WorkflowOutput struct {
	ID               string                `json:"id"`
	Folder           string                `json:"folder"`
	DisplayName      string                `json:"display_name,omitempty"`
	Description      string                `json:"description,omitempty"`
	On               []string              `json:"on"`
	Paths            []string              `json:"paths,omitempty"`
	Changes          []string              `json:"changes,omitempty"`
	Action           string                `json:"action"`
	Worker           string                `json:"worker,omitempty"`
	URL              string                `json:"url,omitempty"`
	Bash             *WorkflowBashOutput   `json:"bash,omitempty"`
	Uses             *WorkflowUsesOutput   `json:"uses,omitempty"`
	Steps            []WorkflowStepOutput  `json:"steps,omitempty"`
	Egress           string                `json:"egress,omitempty"`
	Checks           []string              `json:"checks,omitempty"`
	Secrets          []string              `json:"secrets,omitempty"`
	SecretBindings   map[string]string     `json:"secret_bindings,omitempty"`
	Reveal           []string              `json:"reveal,omitempty"`
	Network          []string              `json:"network,omitempty"`
	Inputs           []WorkflowInputOutput `json:"inputs,omitempty"`
	Manual           *WorkflowManualOutput `json:"manual,omitempty"`
	ConcurrencyGroup string                `json:"concurrency_group,omitempty"`
	ConcurrencyMode  string                `json:"concurrency_mode,omitempty"`
	ExecutionTarget  string                `json:"execution_target,omitempty"`
	RunsOn           []string              `json:"runs_on,omitempty"`
	TargetSlice      string                `json:"target_slice,omitempty"`
	BindingStatus    string                `json:"binding_status,omitempty"`
	Enabled          bool                  `json:"enabled"`
	Required         bool                  `json:"required,omitempty"`
}

type OwnerRuleOutput struct {
	Paths        []string `json:"paths"`
	Owners       []string `json:"owners"`
	Require      int32    `json:"require"`
	RequireHuman int32    `json:"require_human,omitempty"`
}

type CheckOutput struct {
	CheckKey           string   `json:"check_key"`
	Name               string   `json:"name"`
	Folder             string   `json:"folder"`
	ConfigPath         string   `json:"config_path"`
	ProducerWorkflowID string   `json:"producer_workflow_id,omitempty"`
	ProducerMode       string   `json:"producer_mode,omitempty"`
	Paths              []string `json:"paths,omitempty"`
	Required           bool     `json:"required"`
	LocalCI            string   `json:"local_ci,omitempty"`
	InheritedFrom      string   `json:"inherited_from,omitempty"`
}

type SecretOutput struct {
	Name         string   `json:"name"`
	SecretID     string   `json:"secret_id,omitempty"`
	SourceFolder string   `json:"source_folder,omitempty"`
	Paths        []string `json:"paths,omitempty"`
}

type ProblemOutput struct {
	Kind    string `json:"kind"`
	Folder  string `json:"folder"`
	File    string `json:"file"`
	Message string `json:"message"`
}

// Output is the structured JSON representation of `gs policy`.
type Output struct {
	Folder            string            `json:"folder"`
	Account           string            `json:"account"`
	Ref               string            `json:"ref,omitempty"`
	CommitID          string            `json:"commit_id"`
	OwnerConfigPath   string            `json:"owner_config_path,omitempty"`
	OwnerSourceFolder string            `json:"owner_source_folder,omitempty"`
	OwnerRules        []OwnerRuleOutput `json:"owner_rules,omitempty"`
	Checks            []CheckOutput     `json:"checks,omitempty"`
	Workflows         []WorkflowOutput  `json:"workflows,omitempty"`
	Secrets           []SecretOutput    `json:"secrets,omitempty"`
	CanViewSecrets    bool              `json:"can_view_secrets,omitempty"`
	CanManageSecrets  bool              `json:"can_manage_secrets,omitempty"`
	RunnerIDs         []string          `json:"runner_ids,omitempty"`
	RunnerNames       []string          `json:"runner_names,omitempty"`
	Problems          []ProblemOutput   `json:"problems,omitempty"`
}

// NewCommand builds `gs policy`, which shows everything bound to a folder at
// the head of a ref: path owners, checks (including required gates),
// workflows, effective secrets, and the account's default CI runner pool.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var ref string
	cmd := &cobra.Command{
		Use:   "policy [folder]",
		Short: "Show effective owners, checks, workflows, secrets, and CI runners for a folder (default: current directory)",
		Long: "Inspect the effective policy of a canonical folder (such as //acme/services/billing) or the current\n" +
			"directory inside a workspace: nearest .gitslice/config.yaml (owners, checks) and\n" +
			".gitslice/workflows/*.yaml workflow files, effective secrets, and the account's default runner pool.",
		Args: clibase.MaxArgs(1, "gs policy [folder] [--ref <ref>]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			folder := ""
			if len(args) == 1 {
				folder = args[0]
			}
			return runFolderPolicy(app, cmd.Context(), *opts, folder, ref)
		},
	}
	cmd.Flags().StringVar(&ref, "ref", "", "read policy definitions at this ref (default: account main ref)")
	clibase.WithSchemaOutput[Output](cmd)
	return cmd
}

func runFolderPolicy(app clibase.App, ctx context.Context, opts clibase.Options, rawFolder, ref string) error {
	folder, err := clibase.WorkspaceFolder(app.Cwd(), rawFolder)
	if err != nil {
		return err
	}
	var resp *corev1.FolderPolicyResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Workflow().GetFolderPolicy(s.Ctx(), &corev1.GetFolderPolicyRequest{
			Path: folder,
			Ref:  strings.TrimSpace(ref),
		})
		return wrapWorkflowError(err)
	}); err != nil {
		return err
	}
	out := FromProto(resp)
	return clibase.WriteSchemaOutput[Output](app.Stdout(), opts, out, func() error {
		return Print(app.Stdout(), app.Stderr(), out)
	})
}

// FromProto converts a FolderPolicyResponse proto into Output.
func FromProto(resp *corev1.FolderPolicyResponse) Output {
	out := Output{
		Folder:            resp.GetFolder(),
		Account:           resp.GetAccount(),
		Ref:               resp.GetRef(),
		CommitID:          resp.GetCommitId(),
		OwnerConfigPath:   resp.GetOwnerConfigPath(),
		OwnerSourceFolder: resp.GetOwnerSourceFolder(),
		CanViewSecrets:    resp.GetCanViewSecrets(),
		CanManageSecrets:  resp.GetCanManageSecrets(),
		RunnerIDs:         append([]string(nil), resp.GetRunnerIds()...),
		RunnerNames:       append([]string(nil), resp.GetRunnerNames()...),
	}
	for _, rule := range resp.GetOwnerRules() {
		out.OwnerRules = append(out.OwnerRules, OwnerRuleOutput{
			Paths:        append([]string(nil), rule.GetPaths()...),
			Owners:       append([]string(nil), rule.GetOwners()...),
			Require:      rule.GetRequire(),
			RequireHuman: rule.GetRequireHuman(),
		})
	}
	for _, chk := range resp.GetChecks() {
		out.Checks = append(out.Checks, CheckOutput{
			CheckKey:           chk.GetCheckKey(),
			Name:               chk.GetName(),
			Folder:             chk.GetFolder(),
			ConfigPath:         chk.GetConfigPath(),
			ProducerWorkflowID: chk.GetProducerWorkflowId(),
			ProducerMode:       chk.GetProducerMode(),
			Paths:              append([]string(nil), chk.GetPaths()...),
			Required:           chk.GetRequired(),
			LocalCI:            chk.GetLocalCi(),
			InheritedFrom:      chk.GetInheritedFrom(),
		})
	}
	for _, wf := range resp.GetWorkflows() {
		out.Workflows = append(out.Workflows, workflowDefToOutput(wf))
	}
	for _, sec := range resp.GetSecrets() {
		out.Secrets = append(out.Secrets, SecretOutput{
			Name:         sec.GetName(),
			SecretID:     sec.GetSecretId(),
			SourceFolder: sec.GetSourceFolder(),
			Paths:        append([]string(nil), sec.GetPaths()...),
		})
	}
	for _, p := range resp.GetProblems() {
		out.Problems = append(out.Problems, ProblemOutput{
			Kind:    p.GetKind(),
			Folder:  p.GetFolder(),
			File:    p.GetFile(),
			Message: p.GetMessage(),
		})
	}
	return out
}

// Print renders a folder policy in human-readable text format.
func Print(stdout, stderr io.Writer, out Output) error {
	fmt.Fprintf(stdout, "folder: %s\n", clibase.FormatDepotPath(out.Folder))
	if out.Ref != "" {
		fmt.Fprintf(stdout, "ref: %s\n", out.Ref)
	}
	if out.CommitID != "" {
		fmt.Fprintf(stdout, "commit: %s\n", out.CommitID)
	}

	fmt.Fprintln(stdout, "\nOwners:")
	if len(out.OwnerRules) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	} else {
		if out.OwnerConfigPath != "" {
			fmt.Fprintf(stdout, "  source: %s\n", clibase.FormatDepotPath(out.OwnerConfigPath))
		}
		for _, rule := range out.OwnerRules {
			gate := fmt.Sprintf("require=%d", rule.Require)
			if rule.RequireHuman > 0 {
				gate += fmt.Sprintf(" require_human=%d", rule.RequireHuman)
			}
			fmt.Fprintf(stdout, "  %s\t%s\t(%s)\n", strings.Join(rule.Paths, ","), strings.Join(rule.Owners, ","), gate)
		}
	}

	fmt.Fprintln(stdout, "\nChecks:")
	if len(out.Checks) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	} else {
		for _, chk := range out.Checks {
			tags := []string{}
			if chk.Required {
				tags = append(tags, "required")
			}
			if chk.ProducerMode != "" && chk.ProducerMode != "workflow" {
				tags = append(tags, chk.ProducerMode)
			}
			if chk.LocalCI != "" {
				tags = append(tags, "local_ci="+chk.LocalCI)
			}
			origin := chk.InheritedFrom
			if origin == "" && chk.Folder != "" && chk.Folder != out.Folder {
				origin = chk.Folder
			}
			if origin != "" && origin != out.Folder {
				tags = append(tags, "from "+clibase.FormatDepotPath(origin))
			}
			suffix := ""
			if len(tags) > 0 {
				suffix = " [" + strings.Join(tags, ", ") + "]"
			}
			producer := chk.ProducerWorkflowID
			if producer != "" {
				fmt.Fprintf(stdout, "  %s%s\tworkflow=%s\n", chk.CheckKey, suffix, producer)
			} else {
				fmt.Fprintf(stdout, "  %s%s\n", chk.CheckKey, suffix)
			}
		}
	}

	fmt.Fprintln(stdout, "\nWorkflows:")
	if len(out.Workflows) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	} else {
		for _, wf := range out.Workflows {
			fmt.Fprintf(stdout, "  %s\ton %s\t%s %s\n", wf.ID, strings.Join(wf.On, ","), wf.Action, workflowActionSummary(wf))
		}
	}

	fmt.Fprintln(stdout, "\nSecrets:")
	if !out.CanViewSecrets && len(out.Secrets) == 0 {
		fmt.Fprintln(stdout, "  (restricted)")
	} else if len(out.Secrets) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	} else {
		for _, sec := range out.Secrets {
			if sec.SourceFolder != "" {
				origin := "defined here"
				if sec.SourceFolder != out.Folder {
					origin = "inherited from " + clibase.FormatDepotPath(sec.SourceFolder)
				}
				fmt.Fprintf(stdout, "  %s\t(%s)\n", sec.Name, origin)
			} else {
				fmt.Fprintf(stdout, "  %s\n", sec.Name)
			}
		}
	}

	fmt.Fprintln(stdout, "\nRunners:")
	if len(out.RunnerIDs) == 0 {
		fmt.Fprintln(stdout, "  (none configured on account)")
	} else {
		for i, id := range out.RunnerIDs {
			name := ""
			if i < len(out.RunnerNames) {
				name = out.RunnerNames[i]
			}
			if name != "" && name != id {
				fmt.Fprintf(stdout, "  %d. %s (%s)\n", i+1, name, id)
			} else {
				fmt.Fprintf(stdout, "  %d. %s\n", i+1, id)
			}
		}
	}

	for _, p := range out.Problems {
		fmt.Fprintf(stderr, "problem (%s) %s: %s\n", p.Kind, p.File, p.Message)
	}
	return nil
}

func workflowDefToOutput(wf *corev1.WorkflowDefinition) WorkflowOutput {
	out := WorkflowOutput{
		ID:               wf.GetId(),
		Folder:           wf.GetFolder(),
		DisplayName:      wf.GetDisplayName(),
		Description:      wf.GetDescription(),
		On:               append([]string(nil), wf.GetOn()...),
		Paths:            append([]string(nil), wf.GetPaths()...),
		Changes:          append([]string(nil), wf.GetChanges()...),
		Action:           wf.GetAction(),
		Worker:           wf.GetWorker(),
		URL:              wf.GetHttpUrl(),
		Egress:           wf.GetEgress(),
		Secrets:          append([]string(nil), wf.GetSecrets()...),
		SecretBindings:   wf.GetSecretBindings(),
		Reveal:           append([]string(nil), wf.GetReveal()...),
		Network:          append([]string(nil), wf.GetNetwork()...),
		ConcurrencyGroup: wf.GetConcurrencyGroup(),
		ConcurrencyMode:  wf.GetConcurrencyMode(),
		ExecutionTarget:  wf.GetExecutionTarget(),
		RunsOn:           append([]string(nil), wf.GetRunsOn()...),
		TargetSlice:      wf.GetTargetSlice(),
		BindingStatus:    wf.GetBindingStatus(),
		Enabled:          wf.GetEnabled(),
		Required:         wf.GetRequired(),
	}
	for _, chk := range wf.GetChecks() {
		if chk != nil && chk.GetCheckKey() != "" {
			out.Checks = append(out.Checks, chk.GetCheckKey())
		}
	}
	if b := wf.GetBash(); b != nil {
		out.Bash = &WorkflowBashOutput{
			Runtime: b.GetRuntime(), Size: b.GetSize(), Checkout: b.GetCheckout(),
			Script: b.GetScript(), WorkingDir: b.GetWorkingDir(), Include: append([]string(nil), b.GetInclude()...),
			Image: b.GetImage(), HostExec: b.GetHostExec(),
		}
	}
	if u := wf.GetUses(); u != nil {
		out.Uses = &WorkflowUsesOutput{Ref: u.GetRef(), With: u.GetWith()}
	}
	for _, st := range wf.GetSteps() {
		so := WorkflowStepOutput{
			ID: st.GetId(), Name: st.GetName(), Condition: st.GetCondition(),
			Action: st.GetAction(), Worker: st.GetWorker(), URL: st.GetHttpUrl(),
			Checks: append([]string(nil), st.GetChecks()...),
		}
		if u := st.GetUses(); u != nil {
			so.Uses = &WorkflowUsesOutput{Ref: u.GetRef(), With: u.GetWith()}
		}
		if b := st.GetBash(); b != nil {
			so.Bash = &WorkflowBashOutput{
				Runtime: b.GetRuntime(), Size: b.GetSize(), Checkout: b.GetCheckout(),
				Script: b.GetScript(), WorkingDir: b.GetWorkingDir(), Include: append([]string(nil), b.GetInclude()...),
				Image: b.GetImage(), HostExec: b.GetHostExec(),
			}
		}
		out.Steps = append(out.Steps, so)
	}
	if m := wf.GetManual(); m != nil {
		out.Manual = &WorkflowManualOutput{
			Roles: append([]string(nil), m.GetRoles()...), RequireHuman: m.GetRequireHuman(), Confirm: m.GetConfirm(),
		}
	}
	for _, in := range wf.GetInputs() {
		out.Inputs = append(out.Inputs, WorkflowInputOutput{
			Name: in.GetName(), Type: in.GetType(), Description: in.GetDescription(),
			Required: in.GetRequired(), Default: in.GetDefaultValue(), Options: append([]string(nil), in.GetOptions()...),
			Pattern: in.GetPattern(),
		})
	}
	return out
}

func workflowActionSummary(wf WorkflowOutput) string {
	switch wf.Action {
	case "http":
		return wf.URL
	case "uses":
		if wf.Uses != nil {
			return wf.Uses.Ref
		}
		return ""
	case "steps":
		if len(wf.Steps) == 1 {
			return "1 step"
		}
		return fmt.Sprintf("%d steps", len(wf.Steps))
	case "bash":
		parts := []string{}
		if wf.Bash != nil && wf.Bash.Runtime != "" {
			parts = append(parts, wf.Bash.Runtime)
		}
		if wf.Egress != "" {
			parts = append(parts, wf.Egress)
		}
		if wf.Bash != nil && wf.Bash.Script != "" {
			parts = append(parts, wf.Bash.Script)
		}
		return strings.Join(parts, " ")
	default:
		return wf.Worker
	}
}

var workflowErrorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not support v2 workflows",
		Hint:    "Upgrade the server.",
	},
}

func wrapWorkflowError(err error) error {
	return clibase.WithDomainErrorHints(err, workflowErrorHints)
}
