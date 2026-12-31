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

type MergeRuleOutput struct {
	Paths               []string `json:"paths"`
	Strategy            string   `json:"strategy"`
	Recheck             []string `json:"recheck,omitempty"`
	Check               string   `json:"check,omitempty"`
	Command             string   `json:"command,omitempty"`
	RecheckOnBaseChange bool     `json:"recheck_on_base_change,omitempty"`
}

type SchemaRuleOutput struct {
	Paths             []string `json:"paths"`
	Schema            string   `json:"schema,omitempty"`
	FrontmatterSchema string   `json:"frontmatter_schema,omitempty"`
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
	Folder             string             `json:"folder"`
	Account            string             `json:"account"`
	Ref                string             `json:"ref,omitempty"`
	CommitID           string             `json:"commit_id"`
	OwnerConfigPath    string             `json:"owner_config_path,omitempty"`
	OwnerSourceFolder  string             `json:"owner_source_folder,omitempty"`
	OwnerRules         []OwnerRuleOutput  `json:"owner_rules,omitempty"`
	Checks             []CheckOutput      `json:"checks,omitempty"`
	MergeConfigPath    string             `json:"merge_config_path,omitempty"`
	MergeSourceFolder  string             `json:"merge_source_folder,omitempty"`
	MergeOnSubmit      *bool              `json:"merge_on_submit,omitempty"`
	MergeRules         []MergeRuleOutput  `json:"merge_rules,omitempty"`
	SchemaConfigPath   string             `json:"schema_config_path,omitempty"`
	SchemaSourceFolder string             `json:"schema_source_folder,omitempty"`
	SchemaRules        []SchemaRuleOutput `json:"schema_rules,omitempty"`
	Secrets            []SecretOutput     `json:"secrets,omitempty"`
	CanViewSecrets     bool               `json:"can_view_secrets,omitempty"`
	CanManageSecrets   bool               `json:"can_manage_secrets,omitempty"`
	Problems           []ProblemOutput    `json:"problems,omitempty"`
}

// NewCommand builds `gs policy`, which shows the effective governance rules
// bound to a folder at the head of a ref: path owners, governing checks,
// merge rules, file schemas, and effective secrets.
func NewCommand(app clibase.App, opts *clibase.Options) *cobra.Command {
	var ref string
	cmd := &cobra.Command{
		Use:   "policy [folder]",
		Short: "Show effective owners, checks, merge rules, schemas, and secrets for a folder (default: current directory)",
		Long: "Inspect the effective folder policy of a canonical folder (such as //acme/services/billing) or the current\n" +
			"directory inside a workspace: inherited path owners, governing checks, merge policy, file schemas,\n" +
			"and effective secrets resolved down the folder spine.",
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
		Folder:             resp.GetFolder(),
		Account:            resp.GetAccount(),
		Ref:                resp.GetRef(),
		CommitID:           resp.GetCommitId(),
		OwnerConfigPath:    resp.GetOwnerConfigPath(),
		OwnerSourceFolder:  resp.GetOwnerSourceFolder(),
		MergeConfigPath:    resp.GetMergeConfigPath(),
		MergeSourceFolder:  resp.GetMergeSourceFolder(),
		SchemaConfigPath:   resp.GetSchemaConfigPath(),
		SchemaSourceFolder: resp.GetSchemaSourceFolder(),
		CanViewSecrets:     resp.GetCanViewSecrets(),
		CanManageSecrets:   resp.GetCanManageSecrets(),
	}
	if resp.MergeOnSubmit != nil {
		v := resp.GetMergeOnSubmit()
		out.MergeOnSubmit = &v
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
	for _, rule := range resp.GetMergeRules() {
		out.MergeRules = append(out.MergeRules, MergeRuleOutput{
			Paths:               append([]string(nil), rule.GetPaths()...),
			Strategy:            rule.GetStrategy(),
			Recheck:             append([]string(nil), rule.GetRecheck()...),
			Check:               rule.GetCheck(),
			Command:             rule.GetCommand(),
			RecheckOnBaseChange: rule.GetRecheckOnBaseChange(),
		})
	}
	for _, rule := range resp.GetSchemaRules() {
		out.SchemaRules = append(out.SchemaRules, SchemaRuleOutput{
			Paths:             append([]string(nil), rule.GetPaths()...),
			Schema:            rule.GetSchema(),
			FrontmatterSchema: rule.GetFrontmatterSchema(),
		})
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

	fmt.Fprintln(stdout, "\nMerge:")
	if out.MergeOnSubmit == nil && len(out.MergeRules) == 0 {
		fmt.Fprintln(stdout, "  (default)")
	} else {
		if out.MergeConfigPath != "" {
			fmt.Fprintf(stdout, "  source: %s\n", clibase.FormatDepotPath(out.MergeConfigPath))
		}
		if out.MergeOnSubmit != nil {
			fmt.Fprintf(stdout, "  merge_on_submit: %t\n", *out.MergeOnSubmit)
		}
		for _, rule := range out.MergeRules {
			extras := []string{}
			if len(rule.Recheck) > 0 {
				extras = append(extras, "recheck="+strings.Join(rule.Recheck, ","))
			}
			if rule.Check != "" {
				extras = append(extras, "check="+rule.Check)
			}
			if rule.RecheckOnBaseChange {
				extras = append(extras, "recheck_on_base_change")
			}
			if len(extras) > 0 {
				fmt.Fprintf(stdout, "  %s\t%s\t(%s)\n", strings.Join(rule.Paths, ","), rule.Strategy, strings.Join(extras, ", "))
			} else {
				fmt.Fprintf(stdout, "  %s\t%s\n", strings.Join(rule.Paths, ","), rule.Strategy)
			}
		}
	}

	if len(out.SchemaRules) > 0 {
		fmt.Fprintln(stdout, "\nSchemas:")
		if out.SchemaConfigPath != "" {
			fmt.Fprintf(stdout, "  source: %s\n", clibase.FormatDepotPath(out.SchemaConfigPath))
		}
		for _, rule := range out.SchemaRules {
			target := rule.Schema
			if rule.FrontmatterSchema != "" {
				if target != "" {
					target += ", frontmatter=" + rule.FrontmatterSchema
				} else {
					target = "frontmatter=" + rule.FrontmatterSchema
				}
			}
			fmt.Fprintf(stdout, "  %s\t%s\n", strings.Join(rule.Paths, ","), target)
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

	for _, p := range out.Problems {
		fmt.Fprintf(stderr, "problem (%s) %s: %s\n", p.Kind, p.File, p.Message)
	}
	return nil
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
