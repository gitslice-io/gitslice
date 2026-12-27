package cli

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallScriptConversationAttachmentPrompt(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("POSIX sh install script test runs on darwin/linux")
	}

	var installSh string
	for _, candidate := range []string{
		filepath.Join("..", "web", "public", "install.sh"),
		filepath.Join("..", "..", "web", "public", "install.sh"),
	} {
		if abs, err := filepath.Abs(candidate); err == nil {
			if _, statErr := os.Stat(abs); statErr == nil {
				installSh = abs
				break
			}
		}
	}
	if installSh == "" {
		t.Skip("web/public/install.sh not present in this checkout (narrow cli slice)")
	}

	makeFixture := func(t *testing.T) (root, releaseDir, installDir, logFile string) {
		t.Helper()
		root = t.TempDir()
		releaseDir = filepath.Join(root, "release")
		installDir = filepath.Join(root, "bin")
		logFile = filepath.Join(root, "invocations.log")
		if err := os.MkdirAll(releaseDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(installDir, 0o755); err != nil {
			t.Fatal(err)
		}

		fakeGs := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nif [ \"$1\" = \"version\" ]; then echo \"gs v0.99.0\"; fi\nexit 0\n", logFile)
		asset := fmt.Sprintf("gs_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
		tarballPath := filepath.Join(releaseDir, asset)

		f, err := os.Create(tarballPath)
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		body := []byte(fakeGs)
		if err := tw.WriteHeader(&tar.Header{
			Name: "gs",
			Mode: 0o755,
			Size: int64(len(body)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}

		rawArchive, err := os.ReadFile(tarballPath)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(rawArchive)
		checksumLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), asset)
		if err := os.WriteFile(filepath.Join(releaseDir, "checksums.txt"), []byte(checksumLine), 0o644); err != nil {
			t.Fatal(err)
		}
		return root, releaseDir, installDir, logFile
	}

	runInstall := func(t *testing.T, args []string, extraEnv []string, promptLines []string) (string, string) {
		t.Helper()
		root, releaseDir, installDir, logFile := makeFixture(t)
		srv := httptest.NewServer(http.FileServer(http.Dir(releaseDir)))
		defer srv.Close()
		cmd := exec.Command("sh", append([]string{installSh}, args...)...)
		env := []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + root,
			"GS_INSTALL_DIR=" + installDir,
			"GS_DOWNLOAD_BASE=" + srv.URL,
		}
		if promptLines != nil {
			ttyFile := filepath.Join(root, "prompt-tty.txt")
			if err := os.WriteFile(ttyFile, []byte(strings.Join(promptLines, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			env = append(env, "GS_PROMPT_TTY="+ttyFile)
		}
		env = append(env, extraEnv...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh failed: %v\noutput:\n%s", err, string(out))
		}
		invBytes, _ := os.ReadFile(logFile)
		return string(out), string(invBytes)
	}

	t.Run("interactive default selects message-only mode", func(t *testing.T) {
		// 1) skill (default Y -> ""), 2) conversation (default messages -> ""), 3) runner (default N -> "")
		out, inv := runInstall(t, nil, nil, []string{"", "", ""})
		if !strings.Contains(inv, "skill install\n") {
			t.Fatalf("expected skill install, got:\n%s", inv)
		}
		if !strings.Contains(inv, "config set attach_conversation true\n") {
			t.Fatalf("expected attach_conversation true, got:\n%s", inv)
		}
		if !strings.Contains(inv, "config set conversation_mode messages\n") {
			t.Fatalf("expected conversation_mode messages, got:\n%s", inv)
		}
		if strings.Contains(inv, "runner install") {
			t.Fatalf("unexpected runner install:\n%s", inv)
		}
		if !strings.Contains(out, "Enabled scoped agent conversation attachment (mode: messages") {
			t.Fatalf("missing confirmation output:\n%s", out)
		}
	})

	t.Run("interactive full mode choice", func(t *testing.T) {
		out, inv := runInstall(t, nil, nil, []string{"n", "full", "n"})
		if strings.Contains(inv, "skill install") {
			t.Fatalf("unexpected skill install:\n%s", inv)
		}
		if !strings.Contains(inv, "config set attach_conversation true\n") || !strings.Contains(inv, "config set conversation_mode full\n") {
			t.Fatalf("expected full conversation mode, got:\n%s", inv)
		}
		if !strings.Contains(out, "Enabled scoped agent conversation attachment (mode: full") {
			t.Fatalf("missing full mode confirmation:\n%s", out)
		}
	})

	t.Run("interactive opt-out skips config update", func(t *testing.T) {
		out, inv := runInstall(t, nil, nil, []string{"n", "n", "n"})
		if strings.Contains(inv, "attach_conversation") {
			t.Fatalf("expected no attach_conversation config call, got:\n%s", inv)
		}
		if !strings.Contains(out, "Agent conversations: gs config set attach_conversation true") {
			t.Fatalf("missing opt-out hint:\n%s", out)
		}
	})

	t.Run("non-interactive env var and CLI flags", func(t *testing.T) {
		_, inv1 := runInstall(t, nil, []string{"GS_NON_INTERACTIVE=1", "GS_ATTACH_CONVERSATION=1"}, nil)
		if !strings.Contains(inv1, "config set attach_conversation true\n") || !strings.Contains(inv1, "config set conversation_mode messages\n") {
			t.Fatalf("GS_ATTACH_CONVERSATION=1 did not enable messages mode:\n%s", inv1)
		}

		_, inv2 := runInstall(t, []string{"--non-interactive", "--attach-conversation=full"}, nil, nil)
		if !strings.Contains(inv2, "config set attach_conversation true\n") || !strings.Contains(inv2, "config set conversation_mode full\n") {
			t.Fatalf("--attach-conversation=full did not enable full mode:\n%s", inv2)
		}

		out3, inv3 := runInstall(t, []string{"--non-interactive", "--no-attach-conversation"}, nil, nil)
		if strings.Contains(inv3, "attach_conversation") {
			t.Fatalf("--no-attach-conversation unexpectedly set config:\n%s", inv3)
		}
		if !strings.Contains(out3, "Attach scoped agent conversations: gs config set attach_conversation true") {
			t.Fatalf("missing non-interactive optional setup hint:\n%s", out3)
		}
	})

	t.Run("rejects file:// GS_DOWNLOAD_BASE", func(t *testing.T) {
		root, releaseDir, installDir, _ := makeFixture(t)
		cmd := exec.Command("sh", installSh, "--non-interactive")
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + root,
			"GS_INSTALL_DIR=" + installDir,
			"GS_DOWNLOAD_BASE=file://" + releaseDir,
		}
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected install.sh to reject file:// GS_DOWNLOAD_BASE, got success:\n%s", string(out))
		}
		if !strings.Contains(string(out), "invalid GS_DOWNLOAD_BASE") {
			t.Fatalf("expected invalid GS_DOWNLOAD_BASE error, got:\n%s", string(out))
		}
	})
}
