package postgres

import (
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestSelectDiffPatchsetIndexes(t *testing.T) {
	cs := &corev1.Changeset{
		Id:                "cs_1",
		CurrentPatchsetId: "ps_3",
	}
	scanned := []scannedPatchset{
		{patchset: &corev1.Patchset{Id: "ps_1", Number: 1}},
		{patchset: &corev1.Patchset{Id: "ps_2", Number: 2}},
		{patchset: &corev1.Patchset{Id: "ps_3", Number: 3}},
	}

	tests := []struct {
		name         string
		fromSelector string
		toSelector   string
		want         []int
	}{
		{
			name:         "default latest patchset",
			fromSelector: "",
			toSelector:   "",
			want:         []int{2},
		},
		{
			name:         "explicit to by number",
			fromSelector: "",
			toSelector:   "2",
			want:         []int{1},
		},
		{
			name:         "explicit from and to",
			fromSelector: "ps_1",
			toSelector:   "ps_3",
			want:         []int{0, 2},
		},
		{
			name:         "base selector on to implicitly needs first patchset",
			fromSelector: "",
			toSelector:   "base:ps_3",
			want:         []int{0, 2},
		},
		{
			name:         "base selector on explicit from and to",
			fromSelector: "base:2",
			toSelector:   "3",
			want:         []int{1, 2},
		},
		{
			name:         "dotted patchset handle",
			fromSelector: "cs.1",
			toSelector:   "cs.2",
			want:         []int{0, 1},
		},
		{
			name:         "unknown selector returns empty",
			fromSelector: "",
			toSelector:   "ps_missing",
			want:         nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := selectDiffPatchsetIndexes(cs, scanned, tc.fromSelector, tc.toSelector)
			if len(got) != len(tc.want) {
				t.Fatalf("selectDiffPatchsetIndexes(%q, %q) = %v, want %v", tc.fromSelector, tc.toSelector, got, tc.want)
			}
			for _, idx := range tc.want {
				if _, ok := got[idx]; !ok {
					t.Fatalf("missing index %d in %v", idx, got)
				}
			}
		})
	}
}
