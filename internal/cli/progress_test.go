package cli

import (
	"bytes"
	"context"
	"gitslice.io/gitslice/internal/cli/clibase"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

type waitBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	written chan struct{}
}

func newWaitBuffer() *waitBuffer {
	return &waitBuffer{written: make(chan struct{}, 1)}
}

func (w *waitBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	select {
	case w.written <- struct{}{}:
	default:
	}
	return n, err
}

func (w *waitBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *waitBuffer) waitForContains(t *testing.T, substr string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if strings.Contains(w.String(), substr) {
			return
		}
		select {
		case <-w.written:
		case <-deadline:
			t.Fatalf("timed out waiting for %q in progress output:\n%q", substr, w.String())
		}
	}
}

func TestProgressReportsLongRunsOnly(t *testing.T) {
	// A run that ends before the first report prints nothing.
	var quick bytes.Buffer
	p := clibase.StartProgressEvery(clibase.ProgressSink{W: &quick}, "uploading", "files", 10, time.Hour, time.Hour)
	p.Add(10)
	p.Finish()
	if quick.Len() != 0 {
		t.Fatalf("a quick run printed %q", quick.String())
	}

	// A longer one prints a line per interval and a final count.
	slow := newWaitBuffer()
	p = clibase.StartProgressEvery(clibase.ProgressSink{W: slow}, "uploading", "files", 1742, time.Millisecond, 5*time.Millisecond)
	p.Add(500)
	slow.waitForContains(t, "uploading 500/1742 files (28%)")
	p.Add(1242)
	p.Finish()
	p.Finish()
	slowOut := slow.String()
	lines := strings.Split(strings.TrimSpace(slowOut), "\n")
	if len(lines) < 2 {
		t.Fatalf("want progress lines and a final line, got %q", slowOut)
	}
	if !strings.Contains(slowOut, "uploading 500/1742 files (28%)") {
		t.Fatalf("missing an intermediate count:\n%s", slowOut)
	}
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "uploading 1742/1742 files (100%), done in ") {
		t.Fatalf("last line = %q", last)
	}
	if strings.Contains(slowOut, "\r") {
		t.Fatalf("a non-terminal should get plain lines:\n%q", slowOut)
	}

	// On a terminal the line rewrites itself; an unknown total is a count.
	tty := newWaitBuffer()
	p = clibase.StartProgressEvery(clibase.ProgressSink{W: tty, TTY: true}, "hydrating", "files", 0, time.Millisecond, time.Millisecond)
	p.Add(7)
	tty.waitForContains(t, "\r\x1b[Khydrating 7 files")
	p.Finish()
	ttyOut := tty.String()
	if !strings.Contains(ttyOut, "\r\x1b[Khydrating 7 files") || !strings.HasSuffix(ttyOut, "\n") {
		t.Fatalf("tty output = %q", ttyOut)
	}
}

func TestProgressNeedsASink(t *testing.T) {
	if p := startProgress(context.Background(), "syncing", "paths", 3); p != nil {
		t.Fatal("a context without a sink should not report progress")
	}
	var p *clibase.ProgressReporter
	p.Add(1)
	p.Finish()
}

func TestProgressFollowsQuietAndJSON(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want bool
	}{
		{args: []string{"config", "list"}, want: true},
		{args: []string{"config", "list", "--quiet"}, want: false},
		{args: []string{"config", "list", "--json"}, want: false},
	} {
		var stdout, stderr bytes.Buffer
		r := Runner{Home: t.TempDir(), Stdout: &stdout, Stderr: &stderr}
		root := r.rootCommand()
		got := false
		root.SetArgs(tt.args)
		for _, cmd := range root.Commands() {
			if cmd.Name() != "config" {
				continue
			}
			for _, sub := range cmd.Commands() {
				if sub.Name() == "list" {
					sub.RunE = func(cmd *cobra.Command, args []string) error {
						p := startProgress(cmd.Context(), "x", "y", 1)
						got = p != nil
						p.Finish()
						return nil
					}
				}
			}
		}
		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Fatalf("%v: progress = %v, want %v", tt.args, got, tt.want)
		}
	}
}
