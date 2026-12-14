package storage

import "testing"

func TestAutomationArtifactAndCacheObjectKeys(t *testing.T) {
	t.Parallel()

	if got, want := AutomationArtifactObjectKey("deadbeef0123"), "automation-artifacts/deadbeef0123"; got != want {
		t.Fatalf("AutomationArtifactObjectKey() = %q, want %q", got, want)
	}
	if got, want := AutomationArtifactObjectKey("  deadbeef0123  "), "automation-artifacts/deadbeef0123"; got != want {
		t.Fatalf("AutomationArtifactObjectKey(trimmed) = %q, want %q", got, want)
	}

	if got, want := AutomationCacheObjectKey("acme", "cafebabe4567"), "automation-caches/acme/cafebabe4567"; got != want {
		t.Fatalf("AutomationCacheObjectKey() = %q, want %q", got, want)
	}
	if got, want := AutomationCacheObjectKey(" acme ", " cafebabe4567 "), "automation-caches/acme/cafebabe4567"; got != want {
		t.Fatalf("AutomationCacheObjectKey(trimmed) = %q, want %q", got, want)
	}
}
