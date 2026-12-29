package runnerd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/workflowspec"
)

const (
	// DefaultAgentBaseImage is the deterministic base image used to build
	// cached sandbox images for built-in npm-installable coding agent harnesses.
	DefaultAgentBaseImage = "node:22-bookworm-slim"

	agentSandboxImageLabelPrefix = checkexec.AgentSandboxImageLabelKey + "="
)

// ResolveAgentSandboxImage returns the container image to run for a sandboxed
// coding agent harness.
//
// When overrideImage is non-empty, it is validated and returned directly.
// For built-in npm-installable harnesses (claude, codex, opencode), a
// deterministic cached image is built on node:22-bookworm-slim and tagged
// gitslice-agent-sandbox/<harness>:<hash>.
// For harnesses that cannot be auto-installed via npm (agy, custom), an
// actionable error instructs the caller to provide --agent-image or
// action.agent.image.
func ResolveAgentSandboxImage(ctx context.Context, rt checkexec.RuntimeInfo, harness, overrideImage string) (string, error) {
	if override := strings.TrimSpace(overrideImage); override != "" {
		if err := workflowspec.ValidateImageRef(override); err != nil {
			return "", fmt.Errorf("invalid agent container image: %w", err)
		}
		return override, nil
	}

	h := NormalizeAgentHarness(harness)
	dockerfile, err := agentSandboxDockerfile(h)
	if err != nil {
		return "", err
	}
	if !rt.OK() || strings.TrimSpace(rt.Path) == "" {
		if rt.Err != nil {
			return "", fmt.Errorf("container runtime unavailable for agent sandbox image build: %w", rt.Err)
		}
		return "", fmt.Errorf("container runtime unavailable for agent sandbox image build")
	}

	tag := agentSandboxImageTag(h, dockerfile)
	_, cached, err := checkexec.BuildCachedDockerfile(
		ctx,
		rt.Path,
		tag,
		agentSandboxImageLabelPrefix+h,
		dockerfile,
		workflowspec.DefaultBuildTimeout,
	)
	if err != nil {
		return "", fmt.Errorf("build agent sandbox image %s: %w", tag, err)
	}
	if !cached {
		pruneCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		checkexec.PruneAgentSandboxImages(pruneCtx, rt, h, tag)
		cancel()
	}
	return tag, nil
}

func agentHarnessNPMPackage(harness string) (string, bool) {
	switch NormalizeAgentHarness(harness) {
	case "claude":
		return "@anthropic-ai/claude-code", true
	case "codex":
		return "@openai/codex", true
	case "opencode":
		return "opencode-ai", true
	default:
		return "", false
	}
}

func agentSandboxDockerfile(harness string) (string, error) {
	pkg, ok := agentHarnessNPMPackage(harness)
	if !ok {
		return "", fmt.Errorf(
			"agent harness %q requires an explicit container image in --agent-sandbox container mode; specify --agent-image (env %s) or action.agent.image",
			harness,
			AgentImageEnv,
		)
	}

	var b strings.Builder
	b.WriteString("FROM " + DefaultAgentBaseImage + "\n")
	b.WriteString("RUN apt-get update && apt-get install -y --no-install-recommends git curl ca-certificates bash && rm -rf /var/lib/apt/lists/*\n")
	fmt.Fprintf(&b, "RUN npm install -g %s && npm cache clean --force\n", pkg)
	// Optionally install the Linux `gs` CLI into the sandbox image when an
	// install script URL is configured (e.g. GITSLICE_AGENT_GS_INSTALL_URL=https://gitslice.io/install.sh).
	// When unset, the generated image remains self-contained and only pulls
	// Debian packages and the harness npm package; runners that need `gs`
	// inside the container can either set GITSLICE_AGENT_GS_INSTALL_URL or
	// provide a prebuilt image via --agent-image / action.agent.image.
	if installURL := strings.TrimSpace(os.Getenv("GITSLICE_AGENT_GS_INSTALL_URL")); installURL != "" {
		if (strings.HasPrefix(installURL, "https://") || strings.HasPrefix(installURL, "http://")) &&
			!strings.ContainsAny(installURL, " \t\r\n'\"\\$`|;&<>()") {
			fmt.Fprintf(&b, "RUN curl -fsSL '%s' | GS_INSTALL_DIR=/usr/local/bin sh\n", installURL)
		}
	}
	b.WriteString("WORKDIR /workspace\n")
	return b.String(), nil
}

func agentSandboxImageTag(harness, dockerfile string) string {
	sum := sha256.Sum256([]byte(dockerfile))
	return fmt.Sprintf("gitslice-agent-sandbox/%s:%s", NormalizeAgentHarness(harness), hex.EncodeToString(sum[:])[:16])
}
