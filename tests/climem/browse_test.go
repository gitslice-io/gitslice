package climem

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli"
)

func runBrowseForTest(t *testing.T, r cli.Runner, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	r.Stdout, r.Stderr = &stdout, &stderr
	err := r.Run(context.Background(), append([]string{"browse", "--print", "--web-url", "https://gitslice.test"}, args...))
	return strings.TrimSpace(stdout.String()), stderr.String(), err
}

func TestBrowseWarnsAboutMissingSlicesAndPaths(t *testing.T) {
	serverAddr := startAgentSignupServer(t, true)
	r := cli.Runner{Home: t.TempDir(), Dir: t.TempDir()}
	var out bytes.Buffer
	r.Stdout, r.Stderr = &out, &out
	if err := r.Run(context.Background(), []string{"auth", "register-agent", "--server", serverAddr, "--username", "warn-bot", "--email", "owner@example.com", "--quiet"}); err != nil {
		t.Fatalf("register-agent: %v\n%s", err, out.String())
	}

	got, stderr, err := runBrowseForTest(t, r, "/warn-bot/does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://gitslice.test/slices/warn-bot/home?path=%2Fwarn-bot%2Fdoes-not-exist" {
		t.Fatalf("url = %q", got)
	}
	if !strings.Contains(stderr, "/warn-bot/does-not-exist does not exist in warn-bot/home") || !strings.Contains(stderr, "warn-bot/home is private") {
		t.Fatalf("stderr = %q; want missing-path and private-slice warnings", stderr)
	}

	_, stderr, err = runBrowseForTest(t, r, "warn-bot:nope")
	if err != nil || !strings.Contains(stderr, "slice warn-bot/nope does not exist or is not visible to you") {
		t.Fatalf("missing slice: err = %v, stderr = %q", err, stderr)
	}
}
