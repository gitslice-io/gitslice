package svckit

import (
	"context"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
)

// CaptureActorAttribution builds a server-verified storage.ActorAttribution
// from ctx (and auth fallback when ctx carries only SubjectID) for subjectID.
func CaptureActorAttribution(ctx context.Context, auth SubjectLookupStore, subjectID string) storage.ActorAttribution {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return storage.ActorAttribution{}
	}

	var attr storage.ActorAttribution
	attr.ActingSubjectID = subjectID

	if p, ok := authctx.PrincipalFrom(ctx); ok && strings.TrimSpace(p.SubjectID) == subjectID {
		attr.ControllerSubjectID = strings.TrimSpace(p.ControllerSubjectID)
		attr.KeyID = strings.TrimSpace(p.KeyID)
		attr.DaemonID = strings.TrimSpace(p.DaemonID)
		attr.ConversationID = strings.TrimSpace(p.ConversationID)
		if strings.TrimSpace(p.AttestedModel) != "" || strings.TrimSpace(p.AttestedModelFamily) != "" {
			attr.Model = strings.TrimSpace(p.AttestedModel)
			attr.ModelFamily = strings.TrimSpace(p.AttestedModelFamily)
			attr.ModelAttested = true
		}
	}

	if (attr.ControllerSubjectID == "" || (attr.Model == "" && attr.ModelFamily == "")) && auth != nil {
		if subjects, err := auth.SubjectsByIDs(ctx, []string{subjectID}); err == nil {
			if subj, ok := subjects[subjectID]; ok {
				if attr.ControllerSubjectID == "" {
					attr.ControllerSubjectID = strings.TrimSpace(subj.ControllerSubjectID)
				}
				if attr.Model == "" && attr.ModelFamily == "" && (strings.TrimSpace(subj.DefaultModel) != "" || strings.TrimSpace(subj.DefaultModelFamily) != "") {
					attr.Model = strings.TrimSpace(subj.DefaultModel)
					attr.ModelFamily = strings.TrimSpace(subj.DefaultModelFamily)
					attr.ModelAttested = true
				}
			}
		}
	}
	if attr.Model == "" && attr.ModelFamily == "" {
		if declared := authctx.DeclaredModelFrom(ctx); declared != "" {
			attr.Model = declared
			attr.ModelAttested = false
		}
	}
	return attr.Normalize()
}

// WithCapturedAttribution attaches CaptureActorAttribution(ctx, auth, subjectID)
// onto ctx so downstream store writes persist accurate audit metadata.
func WithCapturedAttribution(ctx context.Context, auth SubjectLookupStore, subjectID string) (context.Context, storage.ActorAttribution) {
	attr := CaptureActorAttribution(ctx, auth, subjectID)
	return storage.WithActorAttribution(ctx, attr), attr
}

// EnrichActorAttributions resolves acting_username, controller_username, and
// runner/daemon name across one or more proto ActorAttribution messages in batches.
func EnrichActorAttributions(ctx context.Context, auth SubjectLookupStore, runners storage.RunnerStore, attrs ...*corev1.ActorAttribution) error {
	if len(attrs) == 0 {
		return nil
	}

	needControllerLookup := make([]string, 0)
	seenControllerLookup := make(map[string]struct{})
	for _, attr := range attrs {
		if attr == nil {
			continue
		}
		acting := strings.TrimSpace(attr.GetActingSubjectId())
		if acting == "" {
			continue
		}
		if strings.TrimSpace(attr.GetControllerSubjectId()) == acting {
			attr.ControllerSubjectId = ""
		}
		if strings.TrimSpace(attr.GetControllerSubjectId()) == "" {
			if _, seen := seenControllerLookup[acting]; !seen {
				seenControllerLookup[acting] = struct{}{}
				needControllerLookup = append(needControllerLookup, acting)
			}
		}
	}

	if auth != nil && len(needControllerLookup) > 0 {
		subjects, err := auth.SubjectsByIDs(ctx, needControllerLookup)
		if err != nil {
			return err
		}
		for _, attr := range attrs {
			if attr == nil || strings.TrimSpace(attr.GetControllerSubjectId()) != "" {
				continue
			}
			acting := strings.TrimSpace(attr.GetActingSubjectId())
			if subj, ok := subjects[acting]; ok {
				ctrl := strings.TrimSpace(subj.ControllerSubjectID)
				if ctrl != "" && ctrl != acting {
					attr.ControllerSubjectId = ctrl
				}
			}
		}
	}

	seenSubjects := make(map[string]struct{})
	var subjectIDs []string
	addSubj := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seenSubjects[id]; ok {
			return
		}
		seenSubjects[id] = struct{}{}
		subjectIDs = append(subjectIDs, id)
	}

	seenDaemons := make(map[string]struct{})
	var daemonIDs []string
	addDaemon := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seenDaemons[id]; ok {
			return
		}
		seenDaemons[id] = struct{}{}
		daemonIDs = append(daemonIDs, id)
	}

	for _, attr := range attrs {
		if attr == nil {
			continue
		}
		addSubj(attr.GetActingSubjectId())
		addSubj(attr.GetControllerSubjectId())
		if strings.TrimSpace(attr.GetDaemonName()) == "" {
			addDaemon(attr.GetDaemonId())
		}
	}

	usernames, err := NewSubjectDirectory(auth).Usernames(ctx, subjectIDs...)
	if err != nil {
		return err
	}

	daemonNames := make(map[string]string, len(daemonIDs))
	if runners != nil && len(daemonIDs) > 0 {
		if found, err := runners.GetRunnersByIDs(ctx, daemonIDs); err == nil {
			for dID, d := range found {
				if d == nil {
					continue
				}
				label := strings.TrimSpace(d.GetDisplayName())
				if label == "" {
					label = strings.TrimSpace(d.GetName())
				}
				if label != "" {
					daemonNames[dID] = label
				}
			}
		}
	}

	for _, attr := range attrs {
		if attr == nil {
			continue
		}
		acting := strings.TrimSpace(attr.GetActingSubjectId())
		if acting != "" && strings.TrimSpace(attr.GetActingUsername()) == "" {
			if u := usernames[acting]; u != "" {
				attr.ActingUsername = u
			}
		}
		ctrl := strings.TrimSpace(attr.GetControllerSubjectId())
		if ctrl != "" && ctrl != acting && strings.TrimSpace(attr.GetControllerUsername()) == "" {
			if u := usernames[ctrl]; u != "" {
				attr.ControllerUsername = u
			}
		}
		dID := strings.TrimSpace(attr.GetDaemonId())
		if dID != "" && strings.TrimSpace(attr.GetDaemonName()) == "" {
			if dName := daemonNames[dID]; dName != "" {
				attr.DaemonName = dName
			}
		}
	}
	return nil
}
