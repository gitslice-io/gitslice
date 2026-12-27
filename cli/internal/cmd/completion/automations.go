package completion

import (
	"context"
	"strings"
	"time"

	"github.com/spf13/cobra"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// DefaultAutomationTimeout bounds dynamic `<automation-id>` shell completion
// RPC calls so an unreachable or slow server never stalls interactive tabs.
const DefaultAutomationTimeout = 2 * time.Second

// AutomationSession holds the gRPC client, auth context, and resolved account
// needed to query the account workflow catalog during shell completion.
type AutomationSession struct {
	Client  corev1.AutomationServiceClient
	CallCtx context.Context
	Account string
	Close   func()
}

// AutomationProvider opens a short-lived AutomationSession for completion.
type AutomationProvider struct {
	Timeout time.Duration
	Open    func(ctx context.Context, explicitAccount string) (AutomationSession, error)
}

// CompleteIDs queries the account workflow catalog and returns matching
// `<automation-id>` suggestions (with optional single-line descriptions). Any
// connection, auth, or timeout failure fails silently with no completions.
func (p AutomationProvider) CompleteIDs(cmd *cobra.Command, args []string, toComplete string, manualOnly bool) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return p.completeCatalog(cmd, toComplete, manualOnly)
}

// CompleteFlagValue queries the account workflow catalog for flag values such
// as `--automation <id>`.
func (p AutomationProvider) CompleteFlagValue(cmd *cobra.Command, toComplete string, manualOnly bool) ([]string, cobra.ShellCompDirective) {
	return p.completeCatalog(cmd, toComplete, manualOnly)
}

func (p AutomationProvider) completeCatalog(cmd *cobra.Command, toComplete string, manualOnly bool) ([]string, cobra.ShellCompDirective) {
	if p.Open == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var baseCtx context.Context
	if cmd != nil {
		baseCtx = cmd.Context()
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = DefaultAutomationTimeout
	}
	ctx, cancel := context.WithTimeout(baseCtx, timeout)
	defer cancel()

	var explicitAccount string
	if cmd != nil && cmd.Flags().Lookup("account") != nil {
		explicitAccount, _ = cmd.Flags().GetString("account")
	}
	sess, err := p.Open(ctx, strings.TrimSpace(explicitAccount))
	if err != nil || sess.Client == nil || strings.TrimSpace(sess.Account) == "" {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	if sess.Close != nil {
		defer sess.Close()
	}

	callCtx := sess.CallCtx
	if callCtx == nil {
		callCtx = ctx
	}
	req := &corev1.ListAutomationsRequest{
		Scope:    "account_catalog",
		Account:  strings.TrimSpace(sess.Account),
		PageSize: 200,
	}
	if manualOnly {
		t := true
		req.HasManual = &t
	}
	resp, err := sess.Client.ListAutomations(callCtx, req)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}

	out := make([]string, 0, len(resp.GetAutomations()))
	for _, def := range resp.GetAutomations() {
		id := strings.TrimSpace(def.GetId())
		if id == "" || !strings.HasPrefix(id, toComplete) {
			continue
		}
		if desc := firstLine(def.GetDescription()); desc != "" {
			id += "\t" + desc
		} else if dn := firstLine(def.GetDisplayName()); dn != "" && dn != id {
			id += "\t" + dn
		}
		out = append(out, id)
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	return strings.ReplaceAll(s, "\t", " ")
}
