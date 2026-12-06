package cli

import (
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestReflectionHintForChangeset(t *testing.T) {
	t.Run("single patchset does not suggest reflection", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id:        "cs_1",
			Patchsets: []*corev1.Patchset{{Id: "ps_1", Number: 1}},
		}
		suggested, hint := reflectionHintForChangeset(cs)
		if suggested || hint != "" {
			t.Fatalf("got (%v, %q), want (false, \"\")", suggested, hint)
		}
	})

	t.Run("multiple patchsets suggest reflection", func(t *testing.T) {
		cs := &corev1.Changeset{
			Id: "cs_2",
			Patchsets: []*corev1.Patchset{
				{Id: "ps_1", Number: 1},
				{Id: "ps_2", Number: 2},
			},
		}
		suggested, hint := reflectionHintForChangeset(cs)
		if !suggested {
			t.Fatal("expected reflection_suggested=true for 2 patchsets")
		}
		if !strings.Contains(hint, "2 patchsets") || !strings.Contains(hint, "AGENTS.md") {
			t.Fatalf("unexpected hint: %q", hint)
		}
	})
}
