package storage

import (
	"testing"

	"gitslice.io/gitslice/contracts/owners"
)

func TestEvaluateAgentApprovalsPolicies(t *testing.T) {
	neonAuthor := Subject{
		ID:                  "agent_neon",
		Kind:                "agent",
		ControllerSubjectID: "user_owner",
		DefaultModel:        "neon-2.5-pro",
		DefaultModelFamily:  "google",
	}
	geminiReviewer := Subject{
		ID:                  "agent_gemini",
		Kind:                "agent",
		ControllerSubjectID: "user_owner",
		DefaultModel:        "gemini-2.5-pro",
		DefaultModelFamily:  "google",
	}
	gptReviewer := Subject{
		ID:                  "agent_gpt",
		Kind:                "agent",
		ControllerSubjectID: "user_owner", // Same controller as author, distinct agent subject
		DefaultModel:        "gpt-5.4",
		DefaultModelFamily:  "openai",
	}
	claudeReviewer := Subject{
		ID:                  "agent_claude",
		Kind:                "agent",
		ControllerSubjectID: "user_other",
		DefaultModel:        "claude-sonnet-4-6",
		DefaultModelFamily:  "anthropic",
	}
	humanReviewer := Subject{
		ID:                  "user_alice",
		Kind:                "user",
		ControllerSubjectID: "user_alice",
	}

	t.Run("any counts distinct non-author agents even under same controller and excludes humans and self", func(t *testing.T) {
		res := EvaluateAgentApprovals(AgentApprovalInput{
			AuthorSubjectIDs:    []string{neonAuthor.ID},
			AuthorModelFamilies: []string{"google"},
			Policy: owners.AgentApprovalPolicy{
				Require:     1,
				ModelPolicy: owners.AgentModelPolicyAny,
			},
			Approvals: []AgentApprovalCandidate{
				{Subject: neonAuthor, Model: "neon-2.5-pro", ModelFamily: "google"},
				{Subject: humanReviewer},
				{Subject: gptReviewer, Model: "gpt-5.4", ModelFamily: "openai"},
				// Duplicate approval by same agent counts once.
				{Subject: gptReviewer, Model: "gpt-5.4", ModelFamily: "openai"},
			},
		})
		if res.MatchedCount != 1 {
			t.Fatalf("MatchedCount = %d, want 1", res.MatchedCount)
		}
		if len(res.MatchedSubjects) != 1 || res.MatchedSubjects[0].ID != gptReviewer.ID {
			t.Fatalf("MatchedSubjects = %+v, want [%s]", res.MatchedSubjects, gptReviewer.ID)
		}
	})

	t.Run("same_family requires matching canonical family (gemini matches neon under google)", func(t *testing.T) {
		res := EvaluateAgentApprovals(AgentApprovalInput{
			AuthorSubjectIDs:    []string{neonAuthor.ID},
			AuthorModelFamilies: []string{"neon-2.5-pro"},
			Policy: owners.AgentApprovalPolicy{
				Require:     1,
				ModelPolicy: owners.AgentModelPolicySameFamily,
			},
			Approvals: []AgentApprovalCandidate{
				{Subject: gptReviewer, Model: "gpt-5.4", ModelFamily: "openai"},
				{Subject: geminiReviewer, Model: "gemini-2.5-pro", ModelFamily: "google"},
			},
		})
		if res.MatchedCount != 1 || len(res.MatchedSubjects) != 1 || res.MatchedSubjects[0].ID != geminiReviewer.ID {
			t.Fatalf("same_family matched %+v, want only geminiReviewer", res)
		}
	})

	t.Run("different_family rejects same canonical family (gemini rejected for neon author) and accepts openai/anthropic", func(t *testing.T) {
		res := EvaluateAgentApprovals(AgentApprovalInput{
			AuthorSubjectIDs:    []string{neonAuthor.ID},
			AuthorModelFamilies: []string{"google"},
			Policy: owners.AgentApprovalPolicy{
				Require:     2,
				ModelPolicy: owners.AgentModelPolicyDifferentFamily,
			},
			Approvals: []AgentApprovalCandidate{
				{Subject: geminiReviewer, Model: "gemini-2.5-pro", ModelFamily: "google"},
				{Subject: gptReviewer, Model: "gpt-5.4", ModelFamily: "openai"},
				{Subject: claudeReviewer, Model: "claude-sonnet-4-6", ModelFamily: "anthropic"},
			},
		})
		if res.MatchedCount != 2 {
			t.Fatalf("MatchedCount = %d, want 2 (gpt + claude)", res.MatchedCount)
		}
	})

	t.Run("specific_family accepts only configured families", func(t *testing.T) {
		res := EvaluateAgentApprovals(AgentApprovalInput{
			AuthorSubjectIDs:    []string{neonAuthor.ID},
			AuthorModelFamilies: []string{"google"},
			Policy: owners.AgentApprovalPolicy{
				Require:       1,
				ModelPolicy:   owners.AgentModelPolicySpecificFamily,
				ModelFamilies: []string{"openai"},
			},
			Approvals: []AgentApprovalCandidate{
				{Subject: claudeReviewer, Model: "claude-sonnet-4-6", ModelFamily: "anthropic"},
				{Subject: gptReviewer, Model: "gpt-5.4", ModelFamily: "openai"},
			},
		})
		if res.MatchedCount != 1 || res.MatchedSubjects[0].ID != gptReviewer.ID {
			t.Fatalf("specific_family matched %+v, want only gptReviewer", res)
		}
	})

	t.Run("require_trusted_attestation skips unattested approvals", func(t *testing.T) {
		res := EvaluateAgentApprovals(AgentApprovalInput{
			AuthorSubjectIDs:    []string{neonAuthor.ID},
			AuthorModelFamilies: []string{"google"},
			Policy: owners.AgentApprovalPolicy{
				Require:                   1,
				ModelPolicy:               owners.AgentModelPolicyDifferentFamily,
				RequireTrustedAttestation: true,
			},
			Approvals: []AgentApprovalCandidate{
				{Subject: gptReviewer, Model: "gpt-5.4", ModelFamily: "openai", ModelAttested: false},
				{Subject: claudeReviewer, Model: "claude-sonnet-4-6", ModelFamily: "anthropic", ModelAttested: true},
			},
		})
		if res.MatchedCount != 1 || res.MatchedSubjects[0].ID != claudeReviewer.ID {
			t.Fatalf("require_trusted_attestation matched %+v, want only attested claudeReviewer", res)
		}
	})
}
