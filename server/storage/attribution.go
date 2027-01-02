package storage

import (
	"context"
	"strings"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
)

type actorAttributionKey struct{}

// ActorAttribution captures the server-verified acting subject, controller,
// credential key, daemon, conversation, and model identity for an audited
// mutation (design/36 section 7).
type ActorAttribution struct {
	ActingSubjectID     string
	ControllerSubjectID string
	KeyID               string
	DaemonID            string
	ConversationID      string
	Model               string
	ModelFamily         string
	ModelAttested       bool
}

// Normalize trims whitespace and clears self-referential controller IDs (human
// subjects store controller_subject_id == id in the subjects table for SQL
// distinct-controller counting, whereas audit attribution only records a
// controller when another subject controls the actor).
func (a ActorAttribution) Normalize() ActorAttribution {
	a.ActingSubjectID = strings.TrimSpace(a.ActingSubjectID)
	a.ControllerSubjectID = strings.TrimSpace(a.ControllerSubjectID)
	if a.ControllerSubjectID == a.ActingSubjectID {
		a.ControllerSubjectID = ""
	}
	a.KeyID = strings.TrimSpace(a.KeyID)
	a.DaemonID = strings.TrimSpace(a.DaemonID)
	a.ConversationID = strings.TrimSpace(a.ConversationID)
	a.Model = strings.TrimSpace(a.Model)
	a.ModelFamily = model.NormalizeModelFamily(a.ModelFamily)
	if a.ModelFamily == "" && a.Model != "" {
		a.ModelFamily = model.NormalizeModelFamily(a.Model)
	}
	if a.Model == "" && a.ModelFamily == "" {
		a.ModelAttested = false
	}
	return a
}

// ToProto converts a stored ActorAttribution into its wire representation,
// returning nil when no acting subject is recorded.
func (a ActorAttribution) ToProto() *corev1.ActorAttribution {
	norm := a.Normalize()
	if norm.ActingSubjectID == "" {
		return nil
	}
	return &corev1.ActorAttribution{
		ActingSubjectId:     norm.ActingSubjectID,
		ControllerSubjectId: norm.ControllerSubjectID,
		KeyId:               norm.KeyID,
		DaemonId:            norm.DaemonID,
		ConversationId:      norm.ConversationID,
		Model:               norm.Model,
		ModelFamily:         norm.ModelFamily,
		ModelAttested:       norm.ModelAttested,
	}
}

// ActorAttributionFromProto converts a wire ActorAttribution back into storage
// form.
func ActorAttributionFromProto(p *corev1.ActorAttribution) ActorAttribution {
	if p == nil {
		return ActorAttribution{}
	}
	return ActorAttribution{
		ActingSubjectID:     p.GetActingSubjectId(),
		ControllerSubjectID: p.GetControllerSubjectId(),
		KeyID:               p.GetKeyId(),
		DaemonID:            p.GetDaemonId(),
		ConversationID:      p.GetConversationId(),
		Model:               p.GetModel(),
		ModelFamily:         p.GetModelFamily(),
		ModelAttested:       p.GetModelAttested(),
	}.Normalize()
}

// WithActorAttribution attaches a server-verified ActorAttribution to ctx for
// downstream store writes.
func WithActorAttribution(ctx context.Context, attr ActorAttribution) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, actorAttributionKey{}, attr.Normalize())
}

// ActorAttributionFrom resolves the ActorAttribution for an operation from ctx,
// falling back to authctx.PrincipalFrom(ctx) / authctx.SubjectID(ctx) and then
// fallbackSubjectID. When fallbackSubjectID is non-empty, context metadata is
// only used if its subject matches fallbackSubjectID.
func ActorAttributionFrom(ctx context.Context, fallbackSubjectID string) ActorAttribution {
	fallback := strings.TrimSpace(fallbackSubjectID)
	if ctx != nil {
		if attr, ok := ctx.Value(actorAttributionKey{}).(ActorAttribution); ok && attr.ActingSubjectID != "" {
			if fallback == "" || attr.ActingSubjectID == fallback {
				return attr.Normalize()
			}
		}
		if p, ok := authctx.PrincipalFrom(ctx); ok && strings.TrimSpace(p.SubjectID) != "" {
			if fallback == "" || strings.TrimSpace(p.SubjectID) == fallback {
				attr := ActorAttribution{
					ActingSubjectID:     p.SubjectID,
					ControllerSubjectID: p.ControllerSubjectID,
					KeyID:               p.KeyID,
					DaemonID:            p.DaemonID,
					ConversationID:      p.ConversationID,
				}
				if strings.TrimSpace(p.AttestedModel) != "" || strings.TrimSpace(p.AttestedModelFamily) != "" {
					attr.Model = p.AttestedModel
					attr.ModelFamily = p.AttestedModelFamily
					attr.ModelAttested = true
				} else if declared := authctx.DeclaredModelFrom(ctx); declared != "" {
					attr.Model = declared
					attr.ModelAttested = false
				}
				return attr.Normalize()
			}
		}
		if fallback == "" {
			if sid, ok := authctx.SubjectID(ctx); ok && strings.TrimSpace(sid) != "" {
				attr := ActorAttribution{ActingSubjectID: sid}
				if declared := authctx.DeclaredModelFrom(ctx); declared != "" {
					attr.Model = declared
				}
				return attr.Normalize()
			}
		}
	}
	return ActorAttribution{ActingSubjectID: fallback}.Normalize()
}

// FormatActorAttribution renders an ActorAttribution in the canonical human
// format: "<acting> (for <controller>) via <daemon_name || daemon_id>, conversation <conv_id>".
func FormatActorAttribution(attr *corev1.ActorAttribution, fallbackUsername string) string {
	return model.FormatActorAttribution(attr, fallbackUsername)
}
