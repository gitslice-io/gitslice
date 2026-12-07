package checkexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeLookPath(available map[string]string) func(string) (string, error) {
	return func(name string) (string, error) {
		if path, ok := available[name]; ok {
			return path, nil
		}
		return "", errors.New("not found: " + name)
	}
}

func TestResolveHostShellDefaults(t *testing.T) {
	cases := []struct {
		name      string
		goos      string
		override  string
		available map[string]string
		wantKind  string
		wantPath  string
		wantErr   bool
	}{
		{
			name:      "linux default uses sh",
			goos:      "linux",
			available: map[string]string{"sh": "/bin/sh"},
			wantKind:  "sh",
			wantPath:  "/bin/sh",
		},
		{
			name:      "darwin default uses sh",
			goos:      "darwin",
			available: map[string]string{"sh": "/bin/sh"},
			wantKind:  "sh",
			wantPath:  "/bin/sh",
		},
		{
			name:      "windows prefers sh when git bash is present",
			goos:      "windows",
			available: map[string]string{"sh": `C:\Program Files\Git\usr\bin\sh.exe`, "pwsh": `C:\Program Files\PowerShell\7\pwsh.exe`},
			wantKind:  "sh",
			wantPath:  `C:\Program Files\Git\usr\bin\sh.exe`,
		},
		{
			name:      "windows falls back to pwsh when sh absent",
			goos:      "windows",
			available: map[string]string{"pwsh": `C:\Program Files\PowerShell\7\pwsh.exe`, "powershell.exe": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`},
			wantKind:  "pwsh",
			wantPath:  `C:\Program Files\PowerShell\7\pwsh.exe`,
		},
		{
			name:      "windows falls back to powershell.exe",
			goos:      "windows",
			available: map[string]string{"powershell.exe": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`},
			wantKind:  "powershell",
			wantPath:  `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`,
		},
		{
			name:      "windows falls back to cmd.exe",
			goos:      "windows",
			available: map[string]string{"cmd.exe": `C:\Windows\System32\cmd.exe`},
			wantKind:  "cmd",
			wantPath:  `C:\Windows\System32\cmd.exe`,
		},
		{
			name:      "explicit pwsh override",
			goos:      "windows",
			override:  "pwsh",
			available: map[string]string{"sh": "/bin/sh", "pwsh": "/usr/local/bin/pwsh"},
			wantKind:  "pwsh",
			wantPath:  "/usr/local/bin/pwsh",
		},
		{
			name:      "explicit uppercase PWSH override",
			goos:      "windows",
			override:  " PWSH ",
			available: map[string]string{"pwsh.exe": `C:\Program Files\PowerShell\7\pwsh.exe`},
			wantKind:  "pwsh",
			wantPath:  `C:\Program Files\PowerShell\7\pwsh.exe`,
		},
		{
			name:     "invalid override rejected",
			goos:     "linux",
			override: "fish",
			wantErr:  true,
		},
		{
			name:      "missing explicit shell rejected",
			goos:      "windows",
			override:  "pwsh",
			available: map[string]string{"cmd.exe": `C:\Windows\System32\cmd.exe`},
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveHostShell(tc.goos, tc.override, fakeLookPath(tc.available))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResolveHostShell() = %#v, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveHostShell() error = %v", err)
			}
			if got.Kind != tc.wantKind || got.Path != tc.wantPath {
				t.Fatalf("ResolveHostShell() = %#v, want kind=%q path=%q", got, tc.wantKind, tc.wantPath)
			}
		})
	}
}

func TestResolveScriptShellAndExtensions(t *testing.T) {
	sh, err := ResolveScriptShell("windows", "", fakeLookPath(map[string]string{
		"pwsh": `C:\Program Files\PowerShell\7\pwsh.exe`,
	}))
	if err != nil {
		t.Fatalf("ResolveScriptShell(windows pwsh) error = %v", err)
	}
	if sh.Kind != "pwsh" || sh.ScriptExtension() != ".ps1" {
		t.Fatalf("got %#v ext=%q, want pwsh .ps1", sh, sh.ScriptExtension())
	}

	dir := t.TempDir()
	cmd, scriptPath, err := sh.ScriptCommand(context.Background(), dir, "Write-Host ok\n")
	if err != nil {
		t.Fatalf("ScriptCommand(pwsh) error = %v", err)
	}
	if filepath.Ext(scriptPath) != ".ps1" {
		t.Fatalf("scriptPath = %q, want .ps1", scriptPath)
	}
	if !strings.Contains(strings.Join(cmd.Args, " "), "-File "+scriptPath) {
		t.Fatalf("cmd.Args = %#v, want -File %s", cmd.Args, scriptPath)
	}

	cmdShell := HostShell{Kind: "cmd", Path: `C:\Windows\System32\cmd.exe`}
	cmdExec, batchPath, err := cmdShell.ScriptCommand(context.Background(), dir, "echo hi\necho bye\n")
	if err != nil {
		t.Fatalf("ScriptCommand(cmd) error = %v", err)
	}
	if filepath.Ext(batchPath) != ".cmd" {
		t.Fatalf("batchPath = %q, want .cmd", batchPath)
	}
	data, err := os.ReadFile(batchPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\r\n") {
		t.Fatalf("cmd script should use CRLF line endings, got %q", string(data))
	}
	if len(cmdExec.Args) < 3 || cmdExec.Args[1] != "/D" || cmdExec.Args[2] != "/C" {
		t.Fatalf("cmdExec.Args = %#v, want /D /C", cmdExec.Args)
	}
}
