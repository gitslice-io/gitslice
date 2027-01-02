package buildadapter

import (
	"os"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/contracts/gitslicecfg"
)

// LoadPinnedBuildEnv reads repo-pinned build environment defaults from
// .gitslice/config.yaml (`defaults.env`), filtering strictly to
// graph.TrackedBuildEnvVars so local Gitslice builds align with the slice's
// declared CI/build environment without importing secrets or ambient hooks.
func LoadPinnedBuildEnv(workspaceRoot string) map[string]string {
	if strings.TrimSpace(workspaceRoot) == "" {
		return nil
	}
	cfgPath := filepath.Join(workspaceRoot, filepath.FromSlash(gitslicecfg.UnifiedConfigPath))
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil
	}
	env, err := gitslicecfg.ParseUnifiedEnvelope(data)
	if err != nil || env == nil || env.Defaults == nil {
		return nil
	}
	var defaults struct {
		Env map[string]string `yaml:"env"`
	}
	if err := env.Defaults.Decode(&defaults); err != nil || len(defaults.Env) == 0 {
		return nil
	}
	pinned := make(map[string]string)
	for k, v := range defaults.Env {
		k = strings.TrimSpace(k)
		if !graph.IsTrackedBuildEnvVar(k) {
			continue
		}
		pinned[k] = v
	}
	if len(pinned) == 0 {
		return nil
	}
	return pinned
}
