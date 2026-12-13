// Package gitmirror keeps a Git mirror (such as a GitHub repository) in step
// with a slice's projected history on Gitslice (design/35_git_mirrors.md,
// and design/21_self_hosting.md).
//
// The pure-stdlib Git projection exporter lives in gitslice.io/gitslice/core/gitmirror
// and is re-exported below; this package adds the server-side mirror Runner,
// follower sync, GitHub PR mirroring, LFS hydration, and submodule resolution.
package gitmirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	coregitmirror "gitslice.io/gitslice/core/gitmirror"
)

// The refs Run reads in Config.Dir. The caller points them at the source.
const (
	SourceBranchRef = coregitmirror.SourceBranchRef
	SourceTagsRef   = coregitmirror.SourceTagsRef
)

// ErrDiverged is wrapped by errors about a mirror that has commits or
// contents that did not come from Gitslice.
var ErrDiverged = coregitmirror.ErrDiverged

// Config describes one export.
type Config = coregitmirror.Config

// Result reports what Run wrote to the mirror.
type Result = coregitmirror.Result

// Run exports the slice's projected history from SourceBranchRef to
// cfg.Remote/cfg.Branch, pushing new commits and tags when cfg.Push is true.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	return coregitmirror.Run(ctx, cfg)
}

// Short abbreviates a commit id.
func Short(sha string) string {
	return coregitmirror.Short(sha)
}

type runner struct {
	dir    string
	env    []string
	redact func(string) string
}

func (g runner) run(ctx context.Context, env []string, args ...string) (string, error) {
	return g.runInput(ctx, env, nil, args...)
}

func (g runner) runInput(ctx context.Context, env []string, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.dir
	cmd.Env = append(append(os.Environ(), g.env...), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := fmt.Sprintf("git %s: %v\n%s", strings.Join(redactArgs(args), " "), err, strings.TrimSpace(stderr.String()))
		if g.redact != nil {
			msg = g.redact(msg)
		}
		return "", errors.New(msg)
	}
	return stdout.String(), nil
}

func (g runner) output(ctx context.Context, args ...string) (string, error) {
	out, err := g.run(ctx, nil, args...)
	return strings.TrimSpace(out), err
}

func (g runner) isAncestor(ctx context.Context, ancestor, descendant string) bool {
	_, err := g.run(ctx, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

func redactArgs(args []string) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		if strings.HasPrefix(arg, "http.extraHeader=") {
			arg = "http.extraHeader=<redacted>"
		}
		out[i] = arg
	}
	return out
}
