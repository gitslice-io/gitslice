package climem

import (
	"os/exec"
	"strings"
	"testing"
)

func TestCmdGSExecUsesStdlibOnly(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", "{{range .Deps}}{{.}}\n{{end}}", "gitslice.io/gitslice/cmd/gs-exec").CombinedOutput()
	if err != nil {
		t.Fatalf("go list cmd/gs-exec: %v\n%s", err, out)
	}
	for _, dep := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		dep = strings.TrimSpace(dep)
		if dep == "" {
			continue
		}
		if strings.Contains(dep, ".") && !strings.HasPrefix(dep, "vendor/") {
			t.Fatalf("cmd/gs-exec must remain stdlib-only to keep container image tiny, found non-stdlib dep %q", dep)
		}
	}
}
