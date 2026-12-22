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

type AutomationInputOutput struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Default     string   `json:"default,omitempty"`
	Options     []string `json:"options,omitempty"`
	Pattern     string   `json:"pattern,omitempty"`
}

type AutomationManualOutput struct {
	Roles        []string `json:"roles,omitempty"`
	RequireHuman bool     `json:"require_human,omitempty"`
	Confirm      string   `json:"confirm,omitempty"`
}

type AutomationBashOutput struct {
	Runtime    string   `json:"runtime,omitempty"`
	Size       string   `json:"size,omitempty"`
	Checkout   string   `json:"checkout,omitempty"`
	Script     string   `json:"script,omitempty"`
	WorkingDir string   `json:"working_dir,omitempty"`
	Include    []string `json:"include,omitempty"`
}

type AutomationUsesOutput struct {
	Ref  string            `json:"ref"`
	With map[string]string `json:"with,omitempty"`
}

type AutomationStepOutput struct {
	ID        string                `json:"id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Condition string                `json:"if,omitempty"`
	Action    string                `json:"action"`
	Uses      *AutomationUsesOutput `json:"uses,omitempty"`
	Bash      *AutomationBashOutput `json:"bash,omitempty"`
	Worker    string                `json:"worker,omitempty"`
	URL       string                `json:"url,omitempty"`
	Checks    []string              `json:"checks,omitempty"`
}

type AutomationOutput struct {
	ID             string                  `json:"id"`
	Folder         string                  `json:"folder"`
	Description    string                  `json:"description,omitempty"`
	On             []string                `json:"on"`
	Paths          []string                `json:"paths,omitempty"`
	Changes        []string                `json:"changes,omitempty"`
	Action         string                  `json:"action"`
	Worker         string                  `json:"worker,omitempty"`
	URL            string                  `json:"url,omitempty"`
	Bash           *AutomationBashOutput   `json:"bash,omitempty"`
	Uses           *AutomationUsesOutput   `json:"uses,omitempty"`
	Steps          []AutomationStepOutput  `json:"steps,omitempty"`
	Egress         string                  `json:"egress,omitempty"`
	Checks         []string                `json:"checks,omitempty"`
	Secrets        []string                `json:"secrets,omitempty"`
	SecretBindings map[string]string       `json:"secret_bindings,omitempty"`
	Reveal         []string                `json:"reveal,omitempty"`
	Network        []string                `json:"network,omitempty"`
	Inputs         []AutomationInputOutput `json:"inputs,omitempty"`
	Manual         *AutomationManualOutput `json:"manual,omitempty"`
	Concurrency    string                  `json:"concurrency"`
}

type OwnerRuleOutput struct {
	Paths        []string `json:"paths"`
	Owners       []string `json:"owners"`
	Require      int32    `json:"require"`
	RequireHuman int32    `json:"require_human,omitempty"`
}

type CheckOutput struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Folder     string   `json:"folder"`
	ConfigPath string   `json:"config_path"`
	Run        string   `json:"run"`
	Paths      []string `json:"paths,omitempty"`
	StartedBy  string   `json:"started_by,omitempty"`
	Required   bool     `json:"required"`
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
	Folder            string             `json:"folder"`
	Account           string             `json:"account"`
	Ref               string             `json:"ref,omitempty"`
	CommitID          string             `json:"commit_id"`
	OwnerConfigPath   string             `json:"owner_config_path,omitempty"`
	OwnerSourceFolder string             `json:"owner_source_folder,omitempty"`
	OwnerRules        []OwnerRuleOutput  `json:"owner_rules,omitempty"`
	Checks            []CheckOutput      `json:"checks,omitempty"`
	Automations       []AutomationOutput `json:"automations,omitempty"`
	Secrets           []SecretOutput     `json:"secrets,omitempty"`
	CanViewSecrets    bool               `json:"can_view_secrets,omitempty"`
	CanManageSecrets  bool               `json:"can_manage_secrets,omitempty"`
	CIDaemonIDs       []string           `json:"ci_daemon_ids,omitempty"`
	CIDaemonNames     []string           `json:"ci_daemon_names,omitempty"`
	Problems          []ProblemOutput    `json:"problems,omitempty"`
}

// NewCommand builds `gs policy`, which shows everything bound to a folder at
// the head of a ref: path owners, checks (including required gates),
// automations, effective secrets, and the account's default CI runner pool.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var ref string
	cmd := &cobra.Command{
		Use:   "policy [folder]",
		Short: "Show effective owners, checks, automations, secrets, and CI runners for a folder (default: current directory)",
		Long: "Inspect the effective policy of a canonical folder (such as //acme/services/billing) or the current\n" +
			"directory inside a workspace: nearest .gitslice/config.yaml (owners, checks, automations) and\n" +
			".gitslice/automations/*.yaml split files (with transitional legacy .gitslice/{owners,automations}.yaml\n" +
			"fallback), effective secrets, and the account's default runner pool.",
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
		resp, err = s.Automation().GetFolderPolicy(s.Ctx(), &corev1.GetFolderPolicyRequest{
			Path: folder,
			Ref:  strings.TrimSpace(ref),
		})
		return wrapAutomationError(err)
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
		CIDaemonIDs:       append([]string(nil), resp.GetCiDaemonIds()...),
		CIDaemonNames:     append([]string(nil), resp.GetCiDaemonNames()...),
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
			ID:         chk.GetId(),
			Name:       chk.GetName(),
			Folder:     chk.GetFolder(),
			ConfigPath: chk.GetConfigPath(),
			Run:        chk.GetRun(),
			Paths:      append([]string(nil), chk.GetPaths()...),
			StartedBy:  chk.GetStartedBy(),
			Required:   chk.GetRequired(),
		})
	}
	for _, t := range resp.GetAutomations() {
		out.Automations = append(out.Automations, automationDefToOutput(t))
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
			if chk.StartedBy == "trigger" || chk.StartedBy == "automation" {
				tags = append(tags, "automation-started")
			}
			if chk.Folder != "" && chk.Folder != out.Folder {
				tags = append(tags, "from "+clibase.FormatDepotPath(chk.Folder))
			}
			suffix := ""
			if len(tags) > 0 {
				suffix = " [" + strings.Join(tags, ", ") + "]"
			}
			fmt.Fprintf(stdout, "  %s%s\t%s\n", chk.ID, suffix, chk.Run)
		}
	}

	fmt.Fprintln(stdout, "\nAutomations:")
	if len(out.Automations) == 0 {
		fmt.Fprintln(stdout, "  (none)")
	} else {
		for _, t := range out.Automations {
			fmt.Fprintf(stdout, "  %s\ton %s\t%s %s\n", t.ID, strings.Join(t.On, ","), t.Action, automationActionSummary(t))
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
	if len(out.CIDaemonIDs) == 0 {
		fmt.Fprintln(stdout, "  (none configured on account)")
	} else {
		for i, id := range out.CIDaemonIDs {
			name := ""
			if i < len(out.CIDaemonNames) {
				name = out.CIDaemonNames[i]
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

func automationDefToOutput(t *corev1.AutomationDefinition) AutomationOutput {
	out := AutomationOutput{
		ID: t.GetId(), Folder: t.GetFolder(), Description: t.GetDescription(),
		On: append([]string(nil), t.GetOn()...), Paths: append([]string(nil), t.GetPaths()...),
		Changes: append([]string(nil), t.GetChanges()...), Action: t.GetAction(),
		Worker: t.GetWorker(), URL: t.GetHttpUrl(), Egress: t.GetEgress(),
		Checks: append([]string(nil), t.GetChecks()...), Secrets: append([]string(nil), t.GetSecrets()...),
		SecretBindings: t.GetSecretBindings(),
		Reveal:         append([]string(nil), t.GetReveal()...), Network: append([]string(nil), t.GetNetwork()...),
		Concurrency: t.GetConcurrency(),
	}
	if b := t.GetBash(); b != nil {
		out.Bash = &AutomationBashOutput{
			Runtime: b.GetRuntime(), Size: b.GetSize(), Checkout: b.GetCheckout(),
			Script: b.GetScript(), WorkingDir: b.GetWorkingDir(), Include: append([]string(nil), b.GetInclude()...),
		}
	}
	if u := t.GetUses(); u != nil {
		out.Uses = &AutomationUsesOutput{Ref: u.GetRef(), With: u.GetWith()}
	}
	for _, st := range t.GetSteps() {
		so := AutomationStepOutput{
			ID: st.GetId(), Name: st.GetName(), Condition: st.GetCondition(),
			Action: st.GetAction(), Worker: st.GetWorker(), URL: st.GetHttpUrl(),
			Checks: append([]string(nil), st.GetChecks()...),
		}
		if u := st.GetUses(); u != nil {
			so.Uses = &AutomationUsesOutput{Ref: u.GetRef(), With: u.GetWith()}
		}
		if b := st.GetBash(); b != nil {
			so.Bash = &AutomationBashOutput{
				Runtime: b.GetRuntime(), Size: b.GetSize(), Checkout: b.GetCheckout(),
				Script: b.GetScript(), WorkingDir: b.GetWorkingDir(), Include: append([]string(nil), b.GetInclude()...),
			}
		}
		out.Steps = append(out.Steps, so)
	}
	if m := t.GetManual(); m != nil {
		out.Manual = &AutomationManualOutput{
			Roles: append([]string(nil), m.GetRoles()...), RequireHuman: m.GetRequireHuman(), Confirm: m.GetConfirm(),
		}
	}
	for _, in := range t.GetInputs() {
		out.Inputs = append(out.Inputs, AutomationInputOutput{
			Name: in.GetName(), Type: in.GetType(), Description: in.GetDescription(),
			Required: in.GetRequired(), Default: in.GetDefaultValue(), Options: append([]string(nil), in.GetOptions()...),
			Pattern: in.GetPattern(),
		})
	}
	return out
}

func automationActionSummary(t AutomationOutput) string {
	switch t.Action {
	case "http":
		return t.URL
	case "uses":
		if t.Uses != nil {
			return t.Uses.Ref
		}
		return ""
	case "steps":
		if len(t.Steps) == 1 {
			return "1 step"
		}
		return fmt.Sprintf("%d steps", len(t.Steps))
	case "bash":
		parts := []string{}
		if t.Bash != nil && t.Bash.Runtime != "" {
			parts = append(parts, t.Bash.Runtime)
		}
		if t.Egress != "" {
			parts = append(parts, t.Egress)
		}
		if t.Bash != nil && t.Bash.Script != "" {
			parts = append(parts, t.Bash.Script)
		}
		return strings.Join(parts, " ")
	default:
		return t.Worker
	}
}

var automationErrorHints = clibase.DomainErrorOverrides{
	codes.Unimplemented: {
		Message: "this server does not run automations",
		Hint:    "Upgrade the server.",
	},
}

func wrapAutomationError(err error) error {
	return clibase.WithDomainErrorHints(err, automationErrorHints)
}
