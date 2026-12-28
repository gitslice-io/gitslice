package gitmirror

import "testing"

func TestPushAlertReason(t *testing.T) {
	for _, tc := range []struct {
		msg      string
		failures int
		reason   string
	}{
		{"", 12, ""},
		{"dial tcp: timeout", 3, ""},
		{"dial tcp: timeout", 4, "sync_failed"},
		{"the requested URL returned error: 403", 1, "authentication"},
		{"fatal: Authentication failed for remote", 1, "authentication"},
		{"secret TOKEN is not set for this slice's folders", 1, "authentication"},
		{"push: " + ErrDiverged.Error(), 1, "diverged"},
	} {
		if got := PushAlertReason(tc.msg, tc.failures); got != tc.reason {
			t.Errorf("%q after %d attempts: %q", tc.msg, tc.failures, got)
		}
	}
}
