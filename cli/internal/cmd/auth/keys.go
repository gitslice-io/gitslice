package auth

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

// keysCommands builds gs auth keys (list, create, revoke) and gs auth
// use-key. A lost agent key is replaced by an owner of the agent's account:
// create a key, hand it over, install it with use-key, revoke the lost one.
func keysCommands(app clibase.App, opts *clibase.Options, deps Deps) []*cobra.Command {
	keysCmd := &cobra.Command{
		Use:   "keys",
		Short: "List, create and revoke an agent's API keys",
		Long: `Manage the API keys of an agent. An agent's key is shown once, when it is
created, and the server keeps only a hash of it, so a lost key cannot be read
back. Make a new one instead:

  1. the human who claimed the agent runs
       gs auth keys create --agent <username>
     (or the agent itself, while it still has a working key, without --agent);
  2. the key goes to the agent through a channel you trust, never a chat log;
  3. the agent runs  gs auth use-key  and pastes it (or pipes it in);
  4. revoke the lost key:  gs auth keys revoke <key-id> --agent <username>.

--agent is the agent's account name. You may manage an agent's keys when you are
signed in as that agent, or you own its account (accept its claim at
<web-url>/claims or with gs claims accept).`,
		RunE: clibase.RequireSubcommand("auth keys"),
	}
	clibase.MarkSchemaGroup(keysCmd)
	listAgent := ""
	keysListCmd := &cobra.Command{
		Use:   "list",
		Short: "List an agent's API keys (never their secrets)",
		Args:  clibase.NoArgs("gs auth keys list [--agent username]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKeysList(app, cmd.Context(), *opts, listAgent)
		},
	}
	keysListCmd.Flags().StringVar(&listAgent, "agent", "", "the agent's account name; omit to list your own keys")
	createAgent, createName := "", ""
	var createSlices []string
	var createWritePaths []string
	createRole, createExpires, createPurpose := "", "", ""
	var createMaxChangesets int32
	keysCreateCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new API key for yourself or an agent and print it once",
		Long: `Create a new API key for yourself (without --agent) or for a managed agent.
The key is printed on stdout and never again, so capture it:
  KEY=$(gs auth keys create --slice acme/app --role contributor --write-path 'src/**' --max-changesets 3 --expires 2h)
Everything else goes to stderr. With --json the object carries "secret".`,
		Args: clibase.NoArgs("gs auth keys create [--agent username] [--name label] [--slice account/slice]... [--write-path glob]... [--max-changesets n] [--role reader|contributor|writer] [--expires duration] [--purpose text]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKeysCreate(app, cmd.Context(), *opts, createAPIKeyOptions{
				Agent:         createAgent,
				Name:          createName,
				Slices:        createSlices,
				WritePaths:    createWritePaths,
				MaxChangesets: createMaxChangesets,
				MaxRole:       createRole,
				Expires:       createExpires,
				Purpose:       createPurpose,
			})
		},
	}
	keysCreateCmd.Flags().StringVar(&createAgent, "agent", "", "the agent's account name; omit to create a key for yourself")
	keysCreateCmd.Flags().StringVar(&createName, "name", "", "a label for the key, up to 64 characters (default \"key\")")
	keysCreateCmd.Flags().StringArrayVar(&createSlices, "slice", nil, "limit key access to a slice (<account>/<slice>); repeatable")
	keysCreateCmd.Flags().StringArrayVar(&createWritePaths, "write-path", nil, "limit writes to a depot or single-slice-relative glob (e.g. '//acme/app/src/**' or 'src/**'); repeatable")
	keysCreateCmd.Flags().Int32Var(&createMaxChangesets, "max-changesets", 0, "maximum number of changesets this key may create (0 = unlimited)")
	keysCreateCmd.Flags().StringVar(&createRole, "role", "", "cap maximum role to reader, contributor, or writer")
	keysCreateCmd.Flags().StringVar(&createExpires, "expires", "", "key lifetime as a duration (e.g. 24h or 7d)")
	keysCreateCmd.Flags().StringVar(&createPurpose, "purpose", "", "optional description recorded on the key for auditability")
	revokeAgent := ""
	keysRevokeCmd := &cobra.Command{
		Use:   "revoke <key-id>",
		Short: "Revoke an agent's API key at once",
		Args:  clibase.ExactArgs(1, "gs auth keys revoke <key-id> [--agent username]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKeysRevoke(app, cmd.Context(), *opts, revokeAgent, args[0])
		},
	}
	keysRevokeCmd.Flags().StringVar(&revokeAgent, "agent", "", "the agent's account name; omit to revoke one of your own keys")
	keysCmd.AddCommand(keysListCmd, keysCreateCmd, keysRevokeCmd)

	useServer := deps.defaultServerAddr()
	useKeyFile := ""
	useKeyCmd := &cobra.Command{
		Use:   "use-key",
		Short: "Sign in with an API key an owner created for this agent",
		Long: `Install an API key as this CLI's credential, after checking that the server
accepts it. Read the key from stdin (hidden when you type it), or from --key-file;
it is never taken from a flag, which would put it in your shell history and the
process list.

  printf %s "$KEY" | gs auth use-key
  gs auth use-key --key-file ./new-key`,
		Args: clibase.NoArgs("gs auth use-key [--server addr] [--key-file path]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUseKey(app, deps, cmd.Context(), *opts, useServer, useKeyFile)
		},
	}
	useKeyCmd.Flags().StringVar(&useServer, "server", useServer, "server gRPC address")
	useKeyCmd.Flags().StringVar(&useKeyFile, "key-file", "", "read the key from this file instead of stdin")
	return []*cobra.Command{keysCmd, useKeyCmd}
}

type createAPIKeyOptions struct {
	Agent         string
	Name          string
	Slices        []string
	WritePaths    []string
	MaxChangesets int32
	MaxRole       string
	Expires       string
	Purpose       string
}

func parseAPIKeyDuration(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	const maxAPIKeyDays = math.MaxInt64 / int64(24*time.Hour)
	var dur time.Duration
	if strings.HasSuffix(strings.ToLower(raw), "d") {
		numStr := strings.TrimSpace(raw[:len(raw)-1])
		days, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil || days <= 0 {
			return 0, clibase.UserError("invalid_duration", fmt.Sprintf("invalid --expires duration %q", raw),
				"Use a positive Go duration or day count, such as 1h, 24h, or 7d.")
		}
		if days > maxAPIKeyDays {
			return 0, clibase.UserError("invalid_duration", fmt.Sprintf("--expires duration %q exceeds maximum allowed days (%d)", raw, maxAPIKeyDays),
				"Use a shorter duration, such as 24h, 7d, or 365d.")
		}
		dur = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		dur, err = time.ParseDuration(raw)
		if err != nil {
			return 0, clibase.UserError("invalid_duration", fmt.Sprintf("invalid --expires duration %q: %v", raw, err),
				"Use a positive Go duration or day count, such as 1h, 24h, or 7d.")
		}
	}
	if dur < time.Second {
		return 0, clibase.UserError("invalid_duration", "key expiry duration must be at least 1s",
			"Use a duration of at least 1s, such as 30m, 24h, or 7d.")
	}
	return int64(dur.Seconds()), nil
}

func apiKeyDay(rfc3339 string) string {
	if t, err := time.Parse(time.RFC3339, rfc3339); err == nil {
		return t.UTC().Format("2006-01-02")
	}
	return rfc3339
}

// authKeysError explains the one failure a person can fix: the account named
// is not an agent they may manage.
func authKeysError(err error) error {
	if grpcstatus.Code(err) == codes.NotFound {
		return clibase.UserError("agent_not_found", grpcstatus.Convert(err).Message(),
			"Pass --agent with the account name of an agent you own. Accept its claim first (gs claims list, gs claims accept), or sign in as the agent itself.")
	}
	return err
}

func runKeysList(app clibase.App, ctx context.Context, opts clibase.Options, agent string) error {
	var resp *corev1.ListApiKeysResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Auth().ListApiKeys(s.Ctx(), &corev1.ListApiKeysRequest{Agent: agent})
		return authKeysError(err)
	}); err != nil {
		return err
	}
	keys := make([]clibase.APIKeyOutput, 0, len(resp.Keys))
	for _, key := range resp.Keys {
		keys = append(keys, clibase.APIKeyToOutput(key))
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"account": resp.Account, "agent_subject_id": resp.AgentSubjectId, "keys": keys})
	}
	if opts.Quiet {
		return nil
	}
	owner := resp.Account
	if owner == "" {
		owner = resp.AgentSubjectId
	}
	if len(keys) == 0 {
		fmt.Fprintf(app.Stdout(), "no API keys found for %s\n", owner)
		return nil
	}
	fmt.Fprintf(app.Stdout(), "API keys of %s:\n", owner)
	w := tabwriter.NewWriter(app.Stdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "  ID\tNAME\tSCOPE\tWRITE PATHS\tROLE\tQUOTA\tPARENT\tCREATED\tLAST USED\tSTATE\tPURPOSE")
	for _, key := range keys {
		scope := "unscoped"
		if len(key.Slices) > 0 {
			scope = strings.Join(key.Slices, ",")
		} else if len(key.SliceIDs) > 0 {
			scope = strings.Join(key.SliceIDs, ",")
		}
		writePaths := "-"
		if len(key.WritePaths) > 0 {
			formatted := make([]string, len(key.WritePaths))
			for i, wp := range key.WritePaths {
				if strings.HasPrefix(wp, "/") {
					formatted[i] = clibase.FormatDepotGlob(wp)
				} else {
					formatted[i] = wp
				}
			}
			writePaths = strings.Join(formatted, ",")
		}
		role := key.MaxRole
		if role == "" {
			role = "uncapped"
		}
		quota := "unlimited"
		if key.MaxChangesets > 0 {
			quota = fmt.Sprintf("%d/%d", key.ChangesetsUsed, key.MaxChangesets)
		}
		parent := key.ParentKeyID
		if parent == "" {
			parent = "-"
		}
		purpose := key.Purpose
		if purpose == "" {
			purpose = "-"
		}
		lastUsed, state := "never", "active"
		if key.LastUsedAt != "" {
			lastUsed = apiKeyDay(key.LastUsedAt)
		}
		switch {
		case key.RevokedAt != "":
			state = "revoked " + apiKeyDay(key.RevokedAt)
		case !key.Active:
			state = "expired " + apiKeyDay(key.ExpiresAt)
		case key.ExpiresAt != "":
			state = "expires " + apiKeyDay(key.ExpiresAt)
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			key.ID, key.Name, scope, writePaths, role, quota, parent, apiKeyDay(key.CreatedAt), lastUsed, state, purpose)
	}
	return w.Flush()
}

func runKeysCreate(app clibase.App, ctx context.Context, opts clibase.Options, createOpts createAPIKeyOptions) error {
	expiresInSeconds, err := parseAPIKeyDuration(createOpts.Expires)
	if err != nil {
		return err
	}
	if createOpts.MaxChangesets < 0 {
		return clibase.UserError("invalid_max_changesets", fmt.Sprintf("invalid --max-changesets %d: must be non-negative", createOpts.MaxChangesets),
			"Use 0 for unlimited or a positive integer such as 1, 3, or 10.")
	}
	maxRole, err := model.NormalizeAPIKeyMaxRole(createOpts.MaxRole)
	if err != nil {
		return clibase.UserError("invalid_role", err.Error(), "Use reader, contributor, or writer.")
	}
	wireWritePaths := make([]string, len(createOpts.WritePaths))
	for i, wp := range createOpts.WritePaths {
		trimmed := strings.TrimSpace(wp)
		if strings.HasPrefix(trimmed, "//") {
			trimmed = "/" + strings.TrimLeft(trimmed, "/")
		}
		wireWritePaths[i] = trimmed
	}
	var resp *corev1.CreateApiKeyResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Auth().CreateApiKey(s.Ctx(), &corev1.CreateApiKeyRequest{
			Agent:            createOpts.Agent,
			Name:             createOpts.Name,
			Slices:           createOpts.Slices,
			WritePaths:       wireWritePaths,
			MaxChangesets:    createOpts.MaxChangesets,
			MaxRole:          maxRole,
			ExpiresInSeconds: expiresInSeconds,
			Purpose:          createOpts.Purpose,
		})
		return authKeysError(err)
	}); err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{
			"account": resp.Account, "agent_subject_id": resp.AgentSubjectId,
			"key": clibase.APIKeyToOutput(resp.Key), "secret": resp.Secret,
		})
	}
	if !opts.Quiet {
		owner := resp.Account
		if owner == "" {
			owner = resp.AgentSubjectId
		}
		fmt.Fprintf(app.Stderr(), "created API key %s (%s) for %s. It is shown once; the server keeps only a hash.\n", resp.Key.GetId(), resp.Key.GetName(), owner)
		if createOpts.Agent != "" {
			fmt.Fprintf(app.Stderr(), "Give it to the agent privately, then on the agent: gs auth use-key\n")
			fmt.Fprintf(app.Stderr(), "Revoke the key: gs auth keys revoke %s --agent %s\n", resp.Key.GetId(), resp.Account)
		} else {
			fmt.Fprintf(app.Stderr(), "Use it on a runner or child tool with: gs auth use-key\n")
			fmt.Fprintf(app.Stderr(), "Revoke the key: gs auth keys revoke %s\n", resp.Key.GetId())
		}
	}
	fmt.Fprintln(app.Stdout(), resp.Secret)
	return nil
}

func runKeysRevoke(app clibase.App, ctx context.Context, opts clibase.Options, agent, keyID string) error {
	var resp *corev1.RevokeApiKeyResponse
	if err := app.WithSession(ctx, func(s clibase.Session) error {
		var err error
		resp, err = s.Auth().RevokeApiKey(s.Ctx(), &corev1.RevokeApiKeyRequest{Agent: agent, KeyId: strings.TrimSpace(keyID)})
		return authKeysError(err)
	}); err != nil {
		return err
	}
	key := clibase.APIKeyToOutput(resp.Key)
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"key": key})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "revoked API key %s (%s); it no longer signs anything in\n", key.ID, key.Name)
	return nil
}

func runUseKey(app clibase.App, deps Deps, ctx context.Context, opts clibase.Options, serverAddr, keyFile string) error {
	key, err := readAPIKeyInput(app, keyFile)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(key, model.APIKeyPrefix) {
		return clibase.UserError("invalid_api_key", "that is not an API key (they start with "+model.APIKeyPrefix+")",
			"Use the key printed by gs auth keys create. A browser login token is not an agent key.")
	}
	serverAddr = strings.TrimSpace(serverAddr)
	if serverAddr == "" {
		serverAddr = deps.defaultServerAddr()
	}
	if deps.WithConfigSession == nil {
		return fmt.Errorf("config session provider is not configured")
	}
	cfg := workspace.UserConfig{ServerAddr: serverAddr, Token: key}
	var status *corev1.GetAuthStatusResponse
	if err := deps.WithConfigSession(ctx, cfg, func(s clibase.Session) error {
		// Check the key before it replaces the working credential.
		var err error
		status, err = s.Auth().GetAuthStatus(s.Ctx(), &corev1.GetAuthStatusRequest{})
		if err != nil {
			if grpcstatus.Code(err) == codes.Unauthenticated {
				return clibase.UserError("invalid_api_key", "the server does not accept that key",
					"It may be mistyped, revoked, or from another server (check --server). Ask the agent's owner for a new one: gs auth keys create --agent <username>.")
			}
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	cfg.SubjectID = status.GetSubjectId()
	if existing, err := app.ReadPartialUserConfig(); err == nil {
		cfg.Aliases = existing.Aliases
	}
	if err := app.WriteUserConfig(cfg); err != nil {
		return err
	}
	account := ""
	if accounts := status.GetAccounts(); len(accounts) > 0 {
		account = accounts[0]
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"server_addr": serverAddr, "subject_id": cfg.SubjectID, "account": account})
	}
	if opts.Quiet {
		return nil
	}
	fmt.Fprintf(app.Stdout(), "signed in as %s (account %s); key saved to %s\n", cfg.SubjectID, account, app.UserConfigPath())
	return nil
}

// readAPIKeyInput reads the key from a file, or from stdin: hidden when stdin
// is a terminal, else the whole stream.
func readAPIKeyInput(app clibase.App, keyFile string) (string, error) {
	var raw []byte
	var err error
	stdin := app.Stdin()
	switch {
	case strings.TrimSpace(keyFile) != "":
		raw, err = os.ReadFile(keyFile)
	case clibase.IsTerminal(stdin):
		fmt.Fprint(app.Stderr(), "API key (input is hidden): ")
		raw, err = term.ReadPassword(int(stdin.(*os.File).Fd()))
		fmt.Fprintln(app.Stderr())
	default:
		raw, err = io.ReadAll(io.LimitReader(stdin, 4096))
	}
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", clibase.UserError("api_key_required", "no API key was given",
			`Pipe it in (printf %s "$KEY" | gs auth use-key), pass --key-file, or run gs auth use-key in a terminal and paste it.`)
	}
	return key, nil
}
