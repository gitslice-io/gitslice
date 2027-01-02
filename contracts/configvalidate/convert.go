package configvalidate

import (
	"maps"
	"sort"

	"gitslice.io/gitslice/contracts/agentconfig"
	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/contracts/hooks"
	"gitslice.io/gitslice/contracts/mergerules"
	"gitslice.io/gitslice/contracts/owners"
	"gitslice.io/gitslice/contracts/slicemanifest"
	"gitslice.io/gitslice/contracts/workflowspec"
	configv1 "gitslice.io/gitslice/proto/config/v1"
	configv2 "gitslice.io/gitslice/proto/config/v2"
)

// WorkflowToProto converts a compiled v2 workflow to its canonical protobuf representation.
func WorkflowToProto(wf *workflowspec.CompiledWorkflow) *configv2.WorkflowFile {
	if wf == nil {
		return nil
	}
	out := &configv2.WorkflowFile{
		Version:         workflowspec.SchemaVersionV2,
		Name:            wf.Name,
		Description:     wf.Description,
		Slice:           wf.Slice,
		Enabled:         wf.Enabled,
		InheritDefaults: wf.InheritDefaults,
		On:              triggersToProto(wf.Triggers),
		Inputs:          inputsToProto(wf.Inputs),
		Checks:          checksToProto(wf.Checks),
		Concurrency:     concurrencyToProto(wf.Concurrency),
		Retry:           retryToProto(wf.Retry),
		TimeoutMs:       wf.TimeoutMS,
		Secrets:         cloneStrings(wf.Secrets),
		SecretBindings:  cloneStringMap(wf.SecretBindings),
		Reveal:          cloneStrings(wf.Reveal),
		Network:         cloneStrings(wf.Network),
		Egress:          string(wf.Egress),
		Capabilities:    cloneStrings(wf.Capabilities),
		RunsOn:          runsOnToProto(wf.RunsOn),
		Execution:       executionBodyToProto(wf.ExecutorKind, wf.Bash, wf.Worker, wf.HTTP, wf.Agent, wf.Uses),
	}
	if len(wf.Steps) > 0 {
		out.Steps = make([]*configv2.StepSpec, 0, len(wf.Steps))
		for _, st := range wf.Steps {
			out.Steps = append(out.Steps, stepToProto(st))
		}
	}
	return out
}

// TemplateToProto converts a compiled standalone v2 template to its canonical protobuf representation.
func TemplateToProto(t *workflowspec.CompiledTemplate) *configv2.TemplateFile {
	if t == nil {
		return nil
	}
	out := &configv2.TemplateFile{
		Version:      int32(t.Version),
		Kind:         t.Kind,
		Name:         t.Name,
		Description:  t.Description,
		Inputs:       inputsToProto(t.Inputs),
		Outputs:      outputsToProto(t.Outputs),
		Secrets:      cloneStrings(t.Secrets),
		Reveal:       cloneStrings(t.Reveal),
		Network:      cloneStrings(t.Network),
		Egress:       string(t.Egress),
		Capabilities: cloneStrings(t.Capabilities),
		TimeoutMs:    t.TimeoutMS,
		Retry:        retryToProto(t.Retry),
		RunsOn:       runsOnToProto(t.RunsOn),
		Execution:    executionBodyToProto(t.ExecutorKind, t.Bash, t.Worker, t.HTTP, t.Agent, t.Uses),
	}
	return out
}

// WorkflowDefaultsToProto converts compiled folder defaults to its protobuf representation.
func WorkflowDefaultsToProto(d *workflowspec.WorkflowDefaults) *configv2.WorkflowDefaults {
	if d == nil {
		return nil
	}
	out := &configv2.WorkflowDefaults{
		RunsOn:     runsOnToProto(d.RunsOn),
		Runtime:    d.Runtime,
		Size:       d.Size,
		Container:  containerToProto(d.Container),
		Checkout:   d.Checkout,
		Include:    cloneStrings(d.Include),
		Exclude:    cloneStrings(d.Exclude),
		WorkingDir: d.WorkingDir,
		Env:        cloneStringMap(d.Env),
		Caches:     cachesToProto(d.Caches),
		WarmCaches: cloneStrings(d.WarmCaches),
		TimeoutMs:  d.TimeoutMS,
	}
	if d.HasExplicitCheck || d.LocalCI != "" || d.BaseSensitive != nil || d.ReuseOnRebase != nil {
		cd := &configv2.CheckDefaults{
			LocalCi: string(d.LocalCI),
		}
		if d.BaseSensitive != nil {
			cd.BaseSensitive = *d.BaseSensitive
		} else {
			cd.BaseSensitive = true
		}
		if d.ReuseOnRebase != nil {
			cd.ReuseOnRebase = *d.ReuseOnRebase
		}
		out.Check = cd
	}
	return out
}

// ServicesToProto converts validated folder sidecar services to protobuf representations.
func ServicesToProto(services map[string]workflowspec.ServiceSpec) map[string]*configv2.ServiceSpec {
	if len(services) == 0 {
		return nil
	}
	out := make(map[string]*configv2.ServiceSpec, len(services))
	for name, svc := range services {
		out[name] = &configv2.ServiceSpec{
			Image:          svc.Image,
			Env:            cloneStringMap(svc.Env),
			Ready:          svc.Ready,
			ReadyTimeoutMs: svc.ReadyTimeoutMS,
			Memory:         svc.Memory,
		}
	}
	return out
}

// CheckShorthandToProto converts a desugared config.yaml checks: workflow to its protobuf CheckShorthand representation.
func CheckShorthandToProto(wf workflowspec.CompiledWorkflow) *configv2.CheckShorthand {
	out := &configv2.CheckShorthand{
		Name:        wf.Name,
		Description: wf.Description,
		Enabled:     wf.Enabled,
		RunsOn:      runsOnToProto(wf.RunsOn),
		TimeoutMs:   wf.TimeoutMS,
		Retry:       retryToProto(wf.Retry),
		Secrets:     cloneStrings(wf.Secrets),
		Reveal:      cloneStrings(wf.Reveal),
		Network:     cloneStrings(wf.Network),
		Egress:      string(wf.Egress),
	}
	if len(wf.Triggers) > 0 {
		tr := wf.Triggers[0]
		out.Paths = cloneStrings(tr.Paths)
		out.Changes = cloneStrings(tr.Changes)
		out.Filter = eventFilterToProto(tr.Filter)
	}
	for _, chk := range wf.Checks {
		out.Required = chk.Required
		out.LocalCi = string(chk.LocalCI)
		bs := chk.BaseSensitive
		out.BaseSensitive = &bs
		rr := chk.ReuseOnRebase
		out.ReuseOnRebase = &rr
		out.DependencyPaths = cloneStrings(chk.DependencyPaths)
		out.InvalidationPaths = cloneStrings(chk.InvalidationPaths)
		break
	}
	if wf.Bash != nil {
		out.Container = containerToProto(wf.Bash.Container)
		if wf.Bash.Container != nil {
			out.Services = cloneStrings(wf.Bash.Container.Services)
		}
		out.Run = wf.Bash.Run
		out.Script = wf.Bash.Script
		out.WorkingDir = wf.Bash.WorkingDir
		out.Include = cloneStrings(wf.Bash.Include)
		out.Exclude = cloneStrings(wf.Bash.Exclude)
		out.Env = cloneStringMap(wf.Bash.Env)
		out.Caches = cachesToProto(wf.Bash.Caches)
		out.WarmCaches = cloneStrings(wf.Bash.WarmCaches)
	}
	return out
}

func runsOnToProto(r *workflowspec.RunsOn) *configv2.RunsOnSpec {
	if r == nil {
		return nil
	}
	out := &configv2.RunsOnSpec{
		TrustClass: string(r.TrustClass),
	}
	switch r.TrustClass {
	case workflowspec.TrustClassPool:
		if r.Pool != "" || len(r.Labels) > 0 || r.OS != "" || r.Arch != "" {
			out.Pool = &configv2.PoolTarget{
				Pool:   r.Pool,
				Labels: cloneStrings(r.Labels),
				Os:     r.OS,
				Arch:   r.Arch,
			}
		}
	case workflowspec.TrustClassSelfHosted:
		out.SelfHosted = &configv2.SelfHostedTarget{
			Targets:  cloneStrings(r.Targets),
			HostExec: r.HostExec,
		}
	}
	return out
}

func triggersToProto(triggers []workflowspec.TriggerSpec) *configv2.TriggerSet {
	if len(triggers) == 0 {
		return nil
	}
	ts := &configv2.TriggerSet{}
	for _, tr := range triggers {
		switch tr.Event {
		case "changeset":
			ts.Changeset = &configv2.ChangesetTrigger{
				Paths:   cloneStrings(tr.Paths),
				Changes: cloneStrings(tr.Changes),
				Filter:  eventFilterToProto(tr.Filter),
			}
		case "changeset.created":
			ts.ChangesetCreated = &configv2.ChangesetTrigger{
				Paths:   cloneStrings(tr.Paths),
				Changes: cloneStrings(tr.Changes),
				Filter:  eventFilterToProto(tr.Filter),
			}
		case "changeset.updated":
			ts.ChangesetUpdated = &configv2.ChangesetTrigger{
				Paths:   cloneStrings(tr.Paths),
				Changes: cloneStrings(tr.Changes),
				Filter:  eventFilterToProto(tr.Filter),
			}
		case "changeset.mirrored":
			ts.ChangesetMirrored = &configv2.MirroredTrigger{
				Paths:          cloneStrings(tr.Paths),
				Filter:         eventFilterToProto(tr.Filter),
				MirrorRequired: tr.MirrorRequired,
				BatchMode:      tr.BatchMode,
			}
		case "changeset.approved":
			ts.ChangesetApproved = &configv2.EventTrigger{
				Paths:  cloneStrings(tr.Paths),
				Filter: eventFilterToProto(tr.Filter),
			}
		case "changeset.submitted":
			ts.ChangesetSubmitted = &configv2.EventTrigger{
				Paths:  cloneStrings(tr.Paths),
				Filter: eventFilterToProto(tr.Filter),
			}
		case "changeset.abandoned":
			ts.ChangesetAbandoned = &configv2.EventTrigger{
				Paths:  cloneStrings(tr.Paths),
				Filter: eventFilterToProto(tr.Filter),
			}
		case "changeset.reviewed":
			ts.ChangesetReviewed = &configv2.EventTrigger{
				Paths:  cloneStrings(tr.Paths),
				Filter: eventFilterToProto(tr.Filter),
			}
		case "changeset.commented":
			ts.ChangesetCommented = &configv2.EventTrigger{
				Paths:  cloneStrings(tr.Paths),
				Filter: eventFilterToProto(tr.Filter),
			}
		case "changeset.escalated":
			ts.ChangesetEscalated = &configv2.EventTrigger{
				Paths:  cloneStrings(tr.Paths),
				Filter: eventFilterToProto(tr.Filter),
			}
		case "push":
			ts.Push = &configv2.PushTrigger{
				Paths:   cloneStrings(tr.Paths),
				Changes: cloneStrings(tr.Changes),
				Refs:    cloneStrings(tr.Refs),
				Filter:  eventFilterToProto(tr.Filter),
			}
		case "tag.created":
			ts.TagCreated = &configv2.EventTrigger{
				Paths:  cloneStrings(tr.Paths),
				Filter: eventFilterToProto(tr.Filter),
			}
		case "schedule":
			ts.Schedule = &configv2.ScheduleTrigger{
				Cron:         tr.Cron,
				Timezone:     tr.Timezone,
				MissedPolicy: tr.MissedPolicy,
			}
		case "manual":
			ts.Manual = &configv2.ManualTrigger{
				Roles:        cloneStrings(tr.ManualRoles),
				RequireHuman: tr.RequireHuman,
				Confirm:      tr.Confirm,
			}
		case "webhook":
			ts.Webhook = &configv2.WebhookTrigger{
				Secret:            tr.WebhookSecret,
				SignatureHeader:   tr.SignatureHeader,
				SignatureScheme:   tr.SignatureScheme,
				DeliveryIdHeader:  tr.DeliveryIDHeader,
				RequireDeliveryId: tr.RequireDeliveryID,
				DedupeTtlSec:      int32(tr.DedupeTTLSec),
			}
		case "issue.opened":
			ts.IssueOpened = &configv2.EventTrigger{Paths: cloneStrings(tr.Paths), Filter: eventFilterToProto(tr.Filter)}
		case "issue.updated":
			ts.IssueUpdated = &configv2.EventTrigger{Paths: cloneStrings(tr.Paths), Filter: eventFilterToProto(tr.Filter)}
		case "issue.labeled":
			ts.IssueLabeled = &configv2.EventTrigger{Paths: cloneStrings(tr.Paths), Filter: eventFilterToProto(tr.Filter)}
		case "issue.closed":
			ts.IssueClosed = &configv2.EventTrigger{Paths: cloneStrings(tr.Paths), Filter: eventFilterToProto(tr.Filter)}
		case "issue.commented":
			ts.IssueCommented = &configv2.EventTrigger{Paths: cloneStrings(tr.Paths), Filter: eventFilterToProto(tr.Filter)}
		case "check.completed":
			ts.CheckCompleted = &configv2.CompletionTrigger{
				Workflows:   cloneStrings(tr.CompletionWFs),
				Checks:      cloneStrings(tr.CompletionChecks),
				Conclusions: cloneStrings(tr.Conclusions),
				Filter:      eventFilterToProto(tr.Filter),
			}
		case "workflow.completed":
			ts.WorkflowCompleted = &configv2.CompletionTrigger{
				Workflows:   cloneStrings(tr.CompletionWFs),
				Checks:      cloneStrings(tr.CompletionChecks),
				Conclusions: cloneStrings(tr.Conclusions),
				Filter:      eventFilterToProto(tr.Filter),
			}
		}
	}
	return ts
}

func eventFilterToProto(f *workflowspec.EventFilter) *configv2.EventFilter {
	if f == nil {
		return nil
	}
	out := &configv2.EventFilter{
		Labels:     cloneStrings(f.Labels),
		Slices:     cloneStrings(f.Slices),
		ActorRoles: cloneStrings(f.ActorRoles),
		Verdicts:   cloneStrings(f.Verdicts),
		Severities: cloneStrings(f.Severities),
		Mentioned:  cloneStrings(f.Mentioned),
	}
	if f.ExcludeSelf != nil {
		v := *f.ExcludeSelf
		out.ExcludeSelf = &v
	}
	return out
}

func checksToProto(checks map[string]workflowspec.CompiledCheck) map[string]*configv2.CheckDeclaration {
	if len(checks) == 0 {
		return nil
	}
	keys := make([]string, 0, len(checks))
	for k := range checks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]*configv2.CheckDeclaration, len(checks))
	for _, k := range keys {
		c := checks[k]
		name := c.LocalName
		if name == "" {
			name = c.Key
		}
		from := "workflow"
		switch c.ProducerMode {
		case workflowspec.ProducerExplicit:
			from = "explicit"
		case workflowspec.ProducerStep:
			from = "steps." + c.ProducerStepID
		}
		out[name] = &configv2.CheckDeclaration{
			DisplayName:       c.DisplayName,
			Required:          c.Required,
			From:              from,
			LocalCi:           string(c.LocalCI),
			BaseSensitive:     c.BaseSensitive,
			ReuseOnRebase:     c.ReuseOnRebase,
			DependencyPaths:   cloneStrings(c.DependencyPaths),
			InvalidationPaths: cloneStrings(c.InvalidationPaths),
		}
	}
	return out
}

func concurrencyToProto(c *workflowspec.ConcurrencySpec) *configv2.ConcurrencyConfig {
	if c == nil {
		return nil
	}
	return &configv2.ConcurrencyConfig{
		Group:  c.Group,
		Scope:  c.Scope,
		Policy: c.Policy,
	}
}

func retryToProto(r workflowspec.RetrySpec) *configv2.RetryConfig {
	if r.MaxAttempts == 0 && len(r.On) == 0 && r.Idempotency == "" && !r.AllowSideEffects {
		return nil
	}
	return &configv2.RetryConfig{
		MaxAttempts:      int32(r.MaxAttempts),
		On:               cloneStrings(r.On),
		Idempotency:      r.Idempotency,
		AllowSideEffects: r.AllowSideEffects,
	}
}

func inputsToProto(inputs map[string]workflowspec.InputSpec) map[string]*configv2.InputSpec {
	if len(inputs) == 0 {
		return nil
	}
	out := make(map[string]*configv2.InputSpec, len(inputs))
	for name, spec := range inputs {
		out[name] = &configv2.InputSpec{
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

func outputsToProto(outputs map[string]workflowspec.OutputSpec) map[string]*configv2.OutputSpec {
	if len(outputs) == 0 {
		return nil
	}
	out := make(map[string]*configv2.OutputSpec, len(outputs))
	for name, spec := range outputs {
		out[name] = &configv2.OutputSpec{
			Description: spec.Description,
		}
	}
	return out
}

func executionBodyToProto(
	kind workflowspec.ExecutorKind,
	bash *workflowspec.BashSpec,
	worker *workflowspec.WorkerSpec,
	httpSpec *workflowspec.HTTPSpec,
	agent *workflowspec.AgentSpec,
	uses *workflowspec.UsesSpec,
) *configv2.ExecutionBody {
	switch kind {
	case workflowspec.ExecutorBash:
		if bash == nil {
			return nil
		}
		return &configv2.ExecutionBody{
			Body: &configv2.ExecutionBody_Bash{
				Bash: bashToProto(bash),
			},
		}
	case workflowspec.ExecutorWorker:
		if worker == nil {
			return nil
		}
		return &configv2.ExecutionBody{
			Body: &configv2.ExecutionBody_Worker{
				Worker: &configv2.WorkerSpec{Entry: worker.Entry},
			},
		}
	case workflowspec.ExecutorHTTP:
		if httpSpec == nil {
			return nil
		}
		return &configv2.ExecutionBody{
			Body: &configv2.ExecutionBody_Http{
				Http: &configv2.HttpSpec{
					Url:             httpSpec.URL,
					Headers:         cloneStringMap(httpSpec.Headers),
					Sign:            httpSpec.Sign,
					WaitForCallback: httpSpec.WaitForCallback,
				},
			},
		}
	case workflowspec.ExecutorAgent:
		if agent == nil {
			return nil
		}
		pbAg := &configv2.AgentSpec{
			Harness:               agent.Harness,
			Model:                 agent.Model,
			Role:                  agent.Role,
			WritePaths:            cloneStrings(agent.WritePaths),
			AllowedTools:          cloneStrings(agent.AllowedTools),
			MaxChangesets:         int32(agent.MaxChangesets),
			MaxTurns:              int32(agent.MaxTurns),
			Prompt:                agent.Prompt,
			PromptFile:            agent.PromptFile,
			AllowUntrustedTrigger: agent.AllowUntrustedTrigger,
			Sandbox:               agent.Sandbox,
			Image:                 agent.Image,
			Env:                   cloneStringMap(agent.Env),
		}
		if agent.WarmCache != nil {
			v := *agent.WarmCache
			pbAg.WarmCache = &v
		}
		return &configv2.ExecutionBody{
			Body: &configv2.ExecutionBody_Agent{
				Agent: pbAg,
			},
		}
	case workflowspec.ExecutorUses:
		if uses == nil {
			return nil
		}
		return &configv2.ExecutionBody{
			Body: &configv2.ExecutionBody_Uses{
				Uses: &configv2.UsesSpec{
					Ref:  uses.Ref.Raw,
					With: cloneStringMap(uses.With),
				},
			},
		}
	default:
		return nil
	}
}

func bashToProto(b *workflowspec.BashSpec) *configv2.BashSpec {
	if b == nil {
		return nil
	}
	return &configv2.BashSpec{
		Run:               b.Run,
		Script:            b.Script,
		Runtime:           b.Runtime,
		Size:              b.Size,
		Container:         containerToProto(b.Container),
		Checkout:          b.Checkout,
		Include:           cloneStrings(b.Include),
		Exclude:           cloneStrings(b.Exclude),
		WorkingDir:        b.WorkingDir,
		Env:               cloneStringMap(b.Env),
		Caches:            cachesToProto(b.Caches),
		WarmCaches:        cloneStrings(b.WarmCaches),
		DependencyPaths:   cloneStrings(b.DependencyPaths),
		InvalidationPaths: cloneStrings(b.InvalidationPaths),
	}
}

func containerToProto(c *workflowspec.ContainerSpec) *configv2.ContainerSpec {
	if c == nil {
		return nil
	}
	return &configv2.ContainerSpec{
		Image:              c.Image,
		Build:              buildToProto(c.Build),
		Setup:              cloneStrings(c.Setup),
		Services:           cloneStrings(c.Services),
		Memory:             c.Memory,
		Cpus:               c.CPUs,
		RegistryAuthSecret: c.RegistryAuthSecret,
	}
}

func buildToProto(b *workflowspec.BuildSpec) *configv2.BuildSpec {
	if b == nil {
		return nil
	}
	return &configv2.BuildSpec{
		Context:    b.Context,
		Dockerfile: b.Dockerfile,
		Inputs:     cloneStrings(b.Inputs),
		TimeoutMs:  b.TimeoutMS,
	}
}

func cachesToProto(caches []workflowspec.CacheSpec) []*configv2.CacheSpec {
	if len(caches) == 0 {
		return nil
	}
	out := make([]*configv2.CacheSpec, 0, len(caches))
	for _, c := range caches {
		out = append(out, &configv2.CacheSpec{
			Key:                    c.Key,
			RestoreKeys:            cloneStrings(c.RestoreKeys),
			Paths:                  cloneStrings(c.Paths),
			ShareWithUntrustedRead: c.ShareWithUntrustedRead,
			AllowWithReveal:        c.AllowWithReveal,
		})
	}
	return out
}

func stepToProto(s workflowspec.CompiledStep) *configv2.StepSpec {
	return &configv2.StepSpec{
		Id:              s.ID,
		Name:            s.Name,
		Condition:       s.Condition,
		ContinueOnError: s.ContinueOnError,
		TimeoutMs:       s.TimeoutMS,
		Retry:           retryToProto(s.Retry),
		RunsOn:          runsOnToProto(s.RunsOn),
		Secrets:         cloneStrings(s.Secrets),
		Reveal:          cloneStrings(s.Reveal),
		Network:         cloneStrings(s.Network),
		Egress:          string(s.Egress),
		Capabilities:    cloneStrings(s.Capabilities),
		Execution:       executionBodyToProto(s.ExecutorKind, s.Bash, s.Worker, s.HTTP, s.Agent, s.Uses),
	}
}

func agentApprovalPolicyToProto(p *owners.AgentApprovalPolicy) *configv1.AgentApprovalPolicy {
	if p == nil {
		return nil
	}
	return &configv1.AgentApprovalPolicy{
		Require:                   int32(p.Require),
		ModelPolicy:               p.ModelPolicy,
		ModelFamilies:             cloneStrings(p.ModelFamilies),
		RequireTrustedAttestation: p.RequireTrustedAttestation,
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
		AgentApproval:               agentApprovalPolicyToProto(f.AgentApproval),
		RequireResolvedP0P1:         f.RequireResolvedP0P1,
		BlockOnChangesRequested:     f.BlockOnChangesRequested,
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
				AgentApproval:               agentApprovalPolicyToProto(r.AgentApproval),
				RequireResolvedP0P1:         r.RequireResolvedP0P1,
				BlockOnChangesRequested:     r.BlockOnChangesRequested,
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
		AgentApproval:               pb.GetAgentApproval(),
		RequireResolvedP0P1:         pb.GetRequireResolvedP0P1(),
		BlockOnChangesRequested:     pb.GetBlockOnChangesRequested(),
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
