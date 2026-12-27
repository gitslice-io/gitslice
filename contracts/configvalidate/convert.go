package configvalidate

import (
	"maps"
	"sort"

	"gitslice.io/gitslice/contracts/agentconfig"
	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/owners"
	"gitslice.io/gitslice/contracts/slicemanifest"
	configv1 "gitslice.io/gitslice/proto/config/v1"
)

// AutomationsToProto converts a parsed automationspec.File to its canonical protobuf representation.
func AutomationsToProto(f *automationspec.File) *configv1.AutomationsFile {
	if f == nil {
		return nil
	}
	out := &configv1.AutomationsFile{
		Version:  int32(f.Version),
		Defaults: automationDefaultsToProto(f.Defaults),
	}
	if len(f.Automations) > 0 {
		out.Automations = make(map[string]*configv1.Automation, len(f.Automations))
		for name, auto := range f.Automations {
			out.Automations[name] = automationToProto(auto)
		}
	}
	if len(f.Services) > 0 {
		out.Services = make(map[string]*configv1.ServiceSpec, len(f.Services))
		for name, svc := range f.Services {
			out.Services[name] = &configv1.ServiceSpec{
				Image:          svc.Image,
				Env:            cloneStringMap(svc.Env),
				Ready:          svc.Ready,
				ReadyTimeoutMs: svc.ReadyTimeout.Milliseconds(),
				Memory:         svc.Memory,
			}
		}
	}
	return out
}

func automationDefaultsToProto(d *automationspec.Defaults) *configv1.AutomationDefaults {
	if d == nil {
		return nil
	}
	out := &configv1.AutomationDefaults{
		RunsOn:    cloneStrings(d.RunsOn),
		Checkout:  d.Checkout,
		Exclude:   cloneStrings(d.Exclude),
		Image:     d.Image,
		Build:     buildToProto(d.Build),
		Setup:     cloneStrings(d.Setup),
		Services:  cloneStrings(d.Services),
		Env:       cloneStringMap(d.Env),
		Memory:    d.Memory,
		Cpus:      d.CPUs,
		TimeoutMs: d.Timeout.Milliseconds(),
		LocalCi:   d.LocalCI,
	}
	if d.ContainerNetwork != nil {
		out.ContainerNetwork = *d.ContainerNetwork
	}
	if d.Required != nil {
		out.Required = *d.Required
	}
	if len(d.Cache) > 0 {
		out.Cache = make([]*configv1.BashCacheSpec, 0, len(d.Cache))
		for _, c := range d.Cache {
			out.Cache = append(out.Cache, &configv1.BashCacheSpec{
				Key:         c.Key,
				RestoreKeys: cloneStrings(c.RestoreKeys),
				Paths:       cloneStrings(c.Paths),
			})
		}
	}
	return out
}

func automationToProto(a automationspec.Automation) *configv1.Automation {
	out := &configv1.Automation{
		Description:      a.Description,
		DisplayName:      a.DisplayName,
		Slice:            a.Slice,
		On:               cloneStrings(a.On),
		Paths:            cloneStrings(a.Paths),
		Changes:          cloneStrings(a.Changes),
		Refs:             cloneStrings(a.Refs),
		Inputs:           inputsToProto(a.Inputs),
		Manual:           manualPolicyToProto(a.Manual),
		Secrets:          cloneStrings(a.Secrets),
		SecretBindings:   secretBindingsToProto(a.SecretBindings),
		Reveal:           cloneStrings(a.Reveal),
		Network:          cloneStrings(a.Network),
		Egress:           a.Egress,
		Checks:           cloneStrings(a.Checks),
		Required:         a.Required,
		LocalCi:          a.LocalCI,
		Concurrency:      a.Concurrency,
		ConcurrencyGroup: a.ConcurrencyGroup,
		TimeoutMs:        a.Timeout.Milliseconds(),
		TimeoutExplicit:  a.TimeoutExplicit,
		Retry:            int32(a.Retry),
		Action:           actionToProto(a.Action),
	}
	if a.Enabled != nil {
		v := *a.Enabled
		out.Enabled = &v
	}
	if a.Filter != nil {
		out.Filter = &configv1.EventFilter{
			Labels:     cloneStrings(a.Filter.Labels),
			Slices:     cloneStrings(a.Filter.Slices),
			ActorRoles: cloneStrings(a.Filter.ActorRoles),
		}
	}
	if a.Schedule != nil {
		out.Schedule = &configv1.ScheduleSpec{
			Cron:     a.Schedule.Cron,
			Timezone: a.Schedule.Timezone,
		}
	}
	if a.Webhook != nil {
		out.Webhook = &configv1.InboundWebhookSpec{
			Secret:          a.Webhook.Secret,
			SignatureHeader: a.Webhook.SignatureHeader,
			SignatureScheme: a.Webhook.SignatureScheme,
		}
	}
	return out
}

func inputsToProto(inputs map[string]automationspec.InputSpec) map[string]*configv1.InputSpec {
	if len(inputs) == 0 {
		return nil
	}
	out := make(map[string]*configv1.InputSpec, len(inputs))
	for name, spec := range inputs {
		out[name] = &configv1.InputSpec{
			Type:         spec.Type,
			Description:  spec.Description,
			Required:     spec.Required,
			DefaultValue: spec.Default,
			HasDefault:   spec.HasDefault,
			Options:      cloneStrings(spec.Options),
			Pattern:      spec.Pattern,
		}
	}
	return out
}

func manualPolicyToProto(m *automationspec.ManualPolicy) *configv1.ManualPolicy {
	if m == nil {
		return nil
	}
	return &configv1.ManualPolicy{
		Roles:        cloneStrings(m.Roles),
		RequireHuman: m.RequireHuman,
		Confirm:      m.Confirm,
	}
}

func secretBindingsToProto(bindings map[string]string) []*configv1.SecretBinding {
	if len(bindings) == 0 {
		return nil
	}
	slots := make([]string, 0, len(bindings))
	for slot := range bindings {
		slots = append(slots, slot)
	}
	sort.Strings(slots)
	out := make([]*configv1.SecretBinding, 0, len(slots))
	for _, slot := range slots {
		out = append(out, &configv1.SecretBinding{
			Slot:   slot,
			Secret: bindings[slot],
		})
	}
	return out
}

func actionToProto(act automationspec.Action) *configv1.Action {
	out := &configv1.Action{
		Kind:   act.Kind,
		Worker: act.Worker,
	}
	if act.HTTP != nil {
		out.Http = &configv1.HttpAction{
			Url:             act.HTTP.URL,
			Headers:         cloneStringMap(act.HTTP.Headers),
			Sign:            act.HTTP.Sign,
			WaitForCallback: act.HTTP.WaitForCallback,
		}
	}
	if act.Bash != nil {
		out.Bash = bashActionToProto(act.Bash)
	}
	if act.Uses != nil {
		out.Uses = &configv1.UsesAction{
			Ref:  act.Uses.Ref,
			With: cloneStringMap(act.Uses.With),
		}
	}
	if len(act.Steps) > 0 {
		out.Steps = make([]*configv1.Step, 0, len(act.Steps))
		for _, step := range act.Steps {
			out.Steps = append(out.Steps, stepToProto(step))
		}
	}
	if act.Agent != nil {
		ag := act.Agent
		pbAg := &configv1.AgentAction{
			RunsOn:                cloneStrings(ag.RunsOn),
			Harness:               ag.Harness,
			Model:                 ag.Model,
			Slice:                 ag.Slice,
			Role:                  ag.Role,
			WritePaths:            cloneStrings(ag.WritePaths),
			MaxChangesets:         ag.MaxChangesets,
			MaxTurns:              ag.MaxTurns,
			Prompt:                ag.Prompt,
			PromptFile:            ag.PromptFile,
			AllowUntrustedTrigger: ag.AllowUntrustedEvent,
			Env:                   cloneStringMap(ag.Env),
			Image:                 ag.Image,
			AllowedHosts:          cloneStrings(ag.AllowedHosts),
		}
		if ag.WarmCache != nil {
			v := *ag.WarmCache
			pbAg.WarmCache = &v
		}
		out.Agent = pbAg
	}
	return out
}

func bashActionToProto(b *automationspec.BashAction) *configv1.BashAction {
	if b == nil {
		return nil
	}
	out := &configv1.BashAction{
		Run:              b.Run,
		Script:           b.Script,
		Runtime:          b.Runtime,
		Size:             b.Size,
		Checkout:         b.Checkout,
		Include:          cloneStrings(b.Include),
		Exclude:          cloneStrings(b.Exclude),
		WorkingDir:       b.WorkingDir,
		Env:              cloneStringMap(b.Env),
		RunsOn:           cloneStrings(b.RunsOn),
		Image:            b.Image,
		Build:            buildToProto(b.Build),
		Setup:            cloneStrings(b.Setup),
		Services:         cloneStrings(b.Services),
		Memory:           b.Memory,
		Cpus:             b.CPUs,
		ContainerNetwork: b.ContainerNetwork,
	}
	if len(b.Cache) > 0 {
		out.Cache = make([]*configv1.BashCacheSpec, 0, len(b.Cache))
		for _, c := range b.Cache {
			out.Cache = append(out.Cache, &configv1.BashCacheSpec{
				Key:         c.Key,
				RestoreKeys: cloneStrings(c.RestoreKeys),
				Paths:       cloneStrings(c.Paths),
			})
		}
	}
	return out
}

func stepToProto(s automationspec.StepSpec) *configv1.Step {
	return &configv1.Step{
		Id:              s.ID,
		Name:            s.Name,
		IfCondition:     s.If,
		Secrets:         cloneStrings(s.Secrets),
		SecretBindings:  secretBindingsToProto(s.SecretBindings),
		Reveal:          cloneStrings(s.Reveal),
		Network:         cloneStrings(s.Network),
		Egress:          s.Egress,
		TimeoutMs:       s.Timeout.Milliseconds(),
		TimeoutExplicit: s.TimeoutExplicit,
		Action:          actionToProto(s.Action),
	}
}

func buildToProto(b *checks.Build) *configv1.BuildSpec {
	if b == nil {
		return nil
	}
	return &configv1.BuildSpec{
		Context:    b.Context,
		Dockerfile: b.Dockerfile,
		Inputs:     cloneStrings(b.Inputs),
		TimeoutMs:  b.Timeout.Milliseconds(),
	}
}

// OwnersToProto converts a parsed owners.File to its canonical protobuf representation.
func OwnersToProto(f *owners.File) *configv1.OwnersFile {
	if f == nil {
		return nil
	}
	out := &configv1.OwnersFile{
		Version:                     1,
		Dir:                         f.Dir,
		RequireHumanReviewForAgents: f.RequireHumanReviewForAgents,
		ProtectAgentHarness:         f.ProtectAgentHarness,
	}
	if len(f.Rules) > 0 {
		out.Owners = make([]*configv1.OwnerRule, 0, len(f.Rules))
		for _, r := range f.Rules {
			out.Owners = append(out.Owners, &configv1.OwnerRule{
				Paths:                       cloneStrings(r.Paths),
				Owners:                      cloneStrings(r.Owners),
				Require:                     int32(r.Require),
				RequireHuman:                int32(r.RequireHuman),
				RequireHumanReviewForAgents: r.RequireHumanReviewForAgents,
			})
		}
	}
	return out
}

// MergeToProto converts a parsed mergerules.File to its canonical protobuf representation.
func MergeToProto(f *mergerules.File) *configv1.MergeFile {
	if f == nil {
		return nil
	}
	out := &configv1.MergeFile{
		Version: 1,
		Dir:     f.Dir,
	}
	if f.MergeOnSubmit != nil {
		v := *f.MergeOnSubmit
		out.MergeOnSubmit = &v
	}
	if len(f.Rules) > 0 {
		out.Rules = make([]*configv1.MergeRule, 0, len(f.Rules))
		for _, r := range f.Rules {
			out.Rules = append(out.Rules, &configv1.MergeRule{
				Paths:               cloneStrings(r.Paths),
				Merge:               mergeStrategyToProto(r.Strategy),
				Recheck:             cloneStrings(r.Recheck),
				Command:             r.Command,
				Check:               r.Check,
				RecheckOnBaseChange: r.RecheckOnBaseChange,
			})
		}
	}
	return out
}

// HooksToProto converts a parsed hooks.File to its canonical protobuf representation.
func HooksToProto(f *hooks.File) *configv1.HooksFile {
	if f == nil {
		return nil
	}
	out := &configv1.HooksFile{
		Version: 1,
		Dir:     f.Dir,
	}
	if len(f.Hooks) > 0 {
		out.Hooks = make([]*configv1.HookSpec, 0, len(f.Hooks))
		for _, h := range f.Hooks {
			events := make([]string, 0, len(h.Events))
			for _, ev := range h.Events {
				events = append(events, string(ev))
			}
			out.Hooks = append(out.Hooks, &configv1.HookSpec{
				Name:       h.Name,
				Events:     events,
				Paths:      cloneStrings(h.Paths),
				Run:        h.Run,
				WorkingDir: h.WorkingDir,
				TimeoutMs:  h.Timeout.Milliseconds(),
				Autofix:    h.Autofix,
			})
		}
	}
	return out
}

// AgentToProto converts a parsed agentconfig.File to its canonical protobuf representation.
func AgentToProto(f *agentconfig.File) *configv1.AgentFile {
	if f == nil {
		return nil
	}
	out := &configv1.AgentFile{
		Version:   1,
		Dir:       f.Dir,
		Guides:    cloneStrings(f.Guides),
		Ignore:    cloneStrings(f.Ignore),
		Skills:    cloneStrings(f.Skills),
		Harnesses: cloneStrings(f.Harnesses),
	}
	if len(f.Verify) > 0 {
		out.Verify = make([]*configv1.AgentVerifyCommand, 0, len(f.Verify))
		for _, v := range f.Verify {
			out.Verify = append(out.Verify, &configv1.AgentVerifyCommand{
				Name:       v.Name,
				Run:        v.Run,
				WorkingDir: v.WorkingDir,
			})
		}
	}
	if f.MCP != nil {
		out.Mcp = &configv1.AgentMcpConfig{
			Enabled:  f.MCP.Enabled,
			Endpoint: f.MCP.Endpoint,
			Slice:    f.MCP.Slice,
		}
	}
	return out
}

func mergeStrategyToProto(s mergerules.Strategy) configv1.MergeStrategy {
	switch s {
	case mergerules.AST:
		return configv1.MergeStrategy_MERGE_STRATEGY_AST
	case mergerules.Line:
		return configv1.MergeStrategy_MERGE_STRATEGY_LINE
	case mergerules.Fail:
		return configv1.MergeStrategy_MERGE_STRATEGY_FAIL
	case mergerules.Union:
		return configv1.MergeStrategy_MERGE_STRATEGY_UNION
	case mergerules.Newest:
		return configv1.MergeStrategy_MERGE_STRATEGY_NEWEST
	case mergerules.Ours:
		return configv1.MergeStrategy_MERGE_STRATEGY_OURS
	case mergerules.LWW:
		return configv1.MergeStrategy_MERGE_STRATEGY_LWW
	case mergerules.Recheck:
		return configv1.MergeStrategy_MERGE_STRATEGY_RECHECK
	case mergerules.Regenerate:
		return configv1.MergeStrategy_MERGE_STRATEGY_REGENERATE
	default:
		return configv1.MergeStrategy_MERGE_STRATEGY_UNSPECIFIED
	}
}

func cloneStrings(src []string) []string {
	if len(src) == 0 {
		return nil
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

func cloneStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string]string, len(src))
	maps.Copy(out, src)
	return out
}

// SliceManifestToProto converts a parsed slicemanifest.File to its canonical protobuf representation.
func SliceManifestToProto(f *slicemanifest.File) *configv1.SliceManifestFile {
	if f == nil {
		return nil
	}
	out := &configv1.SliceManifestFile{
		Version:     1,
		Account:     f.Account,
		Slice:       f.Slice,
		Description: f.Description,
		Paths:       cloneStrings(f.Paths),
	}
	if f.Mirror != nil {
		out.Mirror = &configv1.SliceMirrorConfig{
			Mode:                f.Mirror.Mode,
			Url:                 f.Mirror.URL,
			Branch:              f.Mirror.Branch,
			Username:            f.Mirror.Username,
			TokenSecret:         f.Mirror.TokenSecret,
			WebhookSecret:       f.Mirror.WebhookSecret,
			PollIntervalSeconds: f.Mirror.PollIntervalSeconds,
			MirrorChangesets:    f.Mirror.MirrorChangesets,
			ChangesetRefPrefix:  f.Mirror.ChangesetRefPrefix,
			OpenPullRequests:    f.Mirror.OpenPullRequests,
			PrIdentity:          f.Mirror.PRIdentity,
			RequireUserIdentity: f.Mirror.RequireUserIdentity,
		}
	}
	return out
}

// CacheToProto converts a parsed cachecfg.File to its canonical protobuf representation.
func CacheToProto(f *cachecfg.File) *configv1.CacheFile {
	if f == nil {
		return nil
	}
	out := &configv1.CacheFile{
		Version: int32(f.Version),
		Dir:     f.Dir,
	}
	if len(f.Mounts) > 0 {
		out.Mounts = make([]*configv1.CacheMount, 0, len(f.Mounts))
		for _, m := range f.Mounts {
			writeOn := make([]string, 0, len(m.WriteOn))
			for _, w := range m.WriteOn {
				writeOn = append(writeOn, string(w))
			}
			out.Mounts = append(out.Mounts, &configv1.CacheMount{
				Name:             m.Name,
				MountPath:        m.MountPath,
				Key:              m.Key,
				FallbackKeys:     cloneStrings(m.FallbackKeys),
				RetentionSeconds: int64(m.Retention.Seconds()),
				MaxSnapshots:     int32(m.MaxSnapshots),
				WriteOn:          writeOn,
			})
		}
	}
	return out
}

// OwnersSectionToProto converts a parsed owners.File to its ConfigFile OwnersSection representation.
func OwnersSectionToProto(f *owners.File) *configv1.OwnersSection {
	if f == nil {
		return nil
	}
	pb := OwnersToProto(f)
	return &configv1.OwnersSection{
		Rules:                       pb.GetOwners(),
		RequireHumanReviewForAgents: pb.GetRequireHumanReviewForAgents(),
		ProtectAgentHarness:         pb.GetProtectAgentHarness(),
	}
}

// MergeSectionToProto converts a parsed mergerules.File to its ConfigFile MergeSection representation.
func MergeSectionToProto(f *mergerules.File) *configv1.MergeSection {
	if f == nil {
		return nil
	}
	pb := MergeToProto(f)
	return &configv1.MergeSection{
		MergeOnSubmit: pb.MergeOnSubmit,
		Rules:         pb.GetRules(),
	}
}

// CacheSectionToProto converts a parsed cachecfg.File to its ConfigFile CacheSection representation.
func CacheSectionToProto(f *cachecfg.File) *configv1.CacheSection {
	if f == nil {
		return nil
	}
	pb := CacheToProto(f)
	return &configv1.CacheSection{
		Mounts: pb.GetMounts(),
	}
}

// AgentSectionToProto converts a parsed agentconfig.File to its ConfigFile AgentSection representation.
func AgentSectionToProto(f *agentconfig.File) *configv1.AgentSection {
	if f == nil {
		return nil
	}
	pb := AgentToProto(f)
	return &configv1.AgentSection{
		Guides:    pb.GetGuides(),
		Ignore:    pb.GetIgnore(),
		Verify:    pb.GetVerify(),
		Skills:    pb.GetSkills(),
		Mcp:       pb.GetMcp(),
		Harnesses: pb.GetHarnesses(),
	}
}

// SchemasSectionToProto converts a parsed fileschema.Config to its ConfigFile SchemasSection representation.
func SchemasSectionToProto(c *fileschema.Config) *configv1.SchemasSection {
	if c == nil {
		return nil
	}
	out := &configv1.SchemasSection{}
	if len(c.Rules) > 0 {
		out.Rules = make([]*configv1.FileSchemaRule, 0, len(c.Rules))
		for _, r := range c.Rules {
			out.Rules = append(out.Rules, &configv1.FileSchemaRule{
				Paths:             cloneStrings(r.Paths),
				Schema:            r.Schema,
				FrontmatterSchema: r.FrontmatterSchema,
			})
		}
	}
	return out
}

func servicesToProto(services map[string]checks.Service) map[string]*configv1.ServiceSpec {
	if len(services) == 0 {
		return nil
	}
	out := make(map[string]*configv1.ServiceSpec, len(services))
	for name, svc := range services {
		out[name] = &configv1.ServiceSpec{
			Image:          svc.Image,
			Env:            cloneStringMap(svc.Env),
			Ready:          svc.Ready,
			ReadyTimeoutMs: svc.ReadyTimeout.Milliseconds(),
			Memory:         svc.Memory,
		}
	}
	return out
}
