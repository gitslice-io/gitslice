package upgrade

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	"gitslice.io/gitslice/cli/clibase"
)

func canPromptAttachConversation(app clibase.App, opts clibase.Options, d UpgradeDeps) bool {
	if opts.Quiet || opts.NonInteractive || opts.JSONOutput() {
		return false
	}
	if app.Getenv("TERM") == "dumb" || app.Getenv("CI") != "" {
		return false
	}
	if d.Interactive != nil {
		return d.Interactive()
	}
	return clibase.IsTerminal(app.Stdin())
}

// maybePromptAttachConversation asks the user whether to attach scoped
// coding-agent conversations to changesets by default when `attach_conversation`
// has not yet been configured in ~/.gitslice/config.json. In non-interactive
// terminals it prints a concise hint without blocking or mutating config.
func maybePromptAttachConversation(app clibase.App, opts clibase.Options, d UpgradeDeps) {
	if opts.Quiet || opts.JSONOutput() {
		return
	}
	cfg, err := app.ReadPartialUserConfig()
	if err != nil || cfg.AttachConversationConfigured() {
		return
	}
	if !canPromptAttachConversation(app, opts, d) {
		fmt.Fprintf(app.Stderr(), "hint: attach scoped coding-agent conversations to changesets by default with: gs config set attach_conversation true\n")
		return
	}

	fmt.Fprintf(app.Stderr(), "\nAttach scoped coding-agent conversations (Claude Code, Codex, Cursor, OpenCode, Antigravity) to changesets by default?\n")
	fmt.Fprintf(app.Stderr(), "  [M] messages only (default — user & assistant messages, secrets scrubbed)\n")
	fmt.Fprintf(app.Stderr(), "  [f] full (messages, tool calls & reasoning, secrets scrubbed)\n")
	fmt.Fprintf(app.Stderr(), "  [n] no (can enable later via `gs config set attach_conversation true`)\n")
	fmt.Fprintf(app.Stderr(), "Choice [M/f/n]: ")

	stdin := app.Stdin()
	if stdin == nil {
		return
	}
	line, readErr := bufio.NewReader(stdin).ReadString('\n')
	if readErr != nil && readErr != io.EOF {
		return
	}
	if readErr == io.EOF && line == "" {
		return
	}

	answer := strings.ToLower(strings.TrimSpace(line))
	switch answer {
	case "", "m", "msg", "messages", "y", "yes":
		cfg.SetAttachConversation(true)
		cfg.ConversationMode = "messages"
		if err := app.WriteUserConfig(cfg); err != nil {
			fmt.Fprintf(app.Stderr(), "warning: could not save attach_conversation config: %v\n", err)
			return
		}
		fmt.Fprintf(app.Stderr(), "Enabled scoped agent conversation attachment (mode: messages; change anytime with `gs config set attach_conversation false`).\n")
	case "f", "full":
		cfg.SetAttachConversation(true)
		cfg.ConversationMode = "full"
		if err := app.WriteUserConfig(cfg); err != nil {
			fmt.Fprintf(app.Stderr(), "warning: could not save attach_conversation config: %v\n", err)
			return
		}
		fmt.Fprintf(app.Stderr(), "Enabled scoped agent conversation attachment (mode: full; change anytime with `gs config set attach_conversation false`).\n")
	case "n", "no", "off", "false":
		cfg.SetAttachConversation(false)
		if err := app.WriteUserConfig(cfg); err != nil {
			fmt.Fprintf(app.Stderr(), "warning: could not save attach_conversation config: %v\n", err)
			return
		}
		fmt.Fprintf(app.Stderr(), "Skipped automatic agent conversation attachment (enable anytime with `gs config set attach_conversation true`).\n")
	default:
		fmt.Fprintf(app.Stderr(), "Unrecognized choice %q; leaving attach_conversation unset (configure later with `gs config set attach_conversation true`).\n", strings.TrimSpace(line))
	}
}
