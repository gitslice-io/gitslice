//go:build windows

package checkexec

import (
	"context"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
)

func TestRunHostPowerShellOnWindows(t *testing.T) {
	t.Setenv(HostShellEnv, "powershell")
	res, err := Run(context.Background(), t.TempDir(), workflowspec.ExecSpec{
		Run: `Write-Output "pwsh-$env:CHECKEXEC_WIN_VAR"`,
		Env: map[string]string{"CHECKEXEC_WIN_VAR": "ok"},
	})
	if err != nil {
		t.Fatalf("Run(powershell) error = %v", err)
	}
	if res.Status != "passed" || res.ExitCode != 0 {
		t.Fatalf("result = %#v, want passed exit 0", res)
	}
	if strings.TrimSpace(res.Log) != "pwsh-ok" {
		t.Fatalf("log = %q, want pwsh-ok", res.Log)
	}
}

func TestRunHostJobObjectTimeoutOnWindows(t *testing.T) {
	t.Setenv(HostShellEnv, "powershell")
	res, err := Run(context.Background(), t.TempDir(), workflowspec.ExecSpec{
		Run:     `Start-Process -NoNewWindow powershell -ArgumentList "-Command","Start-Sleep -Seconds 30"; Start-Sleep -Seconds 30`,
		Timeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run(timeout) error = %v", err)
	}
	if res.Status != "errored" || !strings.Contains(res.Summary, "timed out") {
		t.Fatalf("result = %#v, want timed out errored", res)
	}
}
