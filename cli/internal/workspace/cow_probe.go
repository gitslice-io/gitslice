package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// CoWProbeResult describes whether copy-on-write cloning works between a
// client cache directory and a target workspace directory.
type CoWProbeResult struct {
	Supported bool
	Disabled  bool
	Mechanism string
	Reason    string
}

// ProbeCoW creates a temporary probe file in cacheRoot and attempts a real CoW
// clone into targetDir, cleaning up both files immediately.
func ProbeCoW(cacheRoot, targetDir string) CoWProbeResult {
	mech := "none"
	switch runtime.GOOS {
	case "darwin":
		mech = "APFS clonefile"
	case "linux":
		mech = "Linux FICLONE"
	}
	if strings.TrimSpace(os.Getenv("GS_DISABLE_COW")) == "1" {
		return CoWProbeResult{Supported: false, Disabled: true, Mechanism: mech, Reason: "GS_DISABLE_COW=1 is set"}
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return CoWProbeResult{Supported: false, Mechanism: mech, Reason: "filesystem reflinks are not implemented on " + runtime.GOOS}
	}
	if err := os.MkdirAll(cacheRoot, 0o700); err != nil {
		return CoWProbeResult{Supported: false, Mechanism: mech, Reason: err.Error()}
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return CoWProbeResult{Supported: false, Mechanism: mech, Reason: err.Error()}
	}
	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	tag := hex.EncodeToString(suffix[:])
	srcPath := filepath.Join(cacheRoot, ".gs-cow-probe-src-"+tag)
	if err := os.WriteFile(srcPath, []byte("gitslice-cow-probe\n"), 0o400); err != nil {
		return CoWProbeResult{Supported: false, Mechanism: mech, Reason: err.Error()}
	}
	defer os.Remove(srcPath)

	w, err := NewConfinedWriter(targetDir)
	if err != nil {
		return CoWProbeResult{Supported: false, Mechanism: mech, Reason: err.Error()}
	}
	defer w.Close()

	dstRel := ".gs-cow-probe-dst-" + tag
	dstPath := filepath.Join(targetDir, dstRel)
	defer os.Remove(dstPath)

	_, _, cloned, err := w.CloneFromFile(dstRel, 0o100644, srcPath)
	if err != nil {
		return CoWProbeResult{Supported: false, Mechanism: mech, Reason: err.Error()}
	}
	if !cloned {
		return CoWProbeResult{Supported: false, Mechanism: mech, Reason: "filesystem does not support reflinks or cache and workspace are on different volumes"}
	}
	return CoWProbeResult{Supported: true, Mechanism: mech}
}
