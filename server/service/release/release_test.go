package release

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestReleaseAssetNamePatternAndObjectKey(t *testing.T) {
	valid := []string{"gs_linux_amd64.tar.gz", "checksums.txt", "app-v1.0.0+build1.zip"}
	for _, name := range valid {
		if !releaseAssetNamePattern.MatchString(name) {
			t.Errorf("expected asset name %q to be valid", name)
		}
	}
	invalid := []string{"", "../secret", ".hidden", "foo/bar", "a b"}
	for _, name := range invalid {
		if releaseAssetNamePattern.MatchString(name) {
			t.Errorf("expected asset name %q to be invalid", name)
		}
	}
	if got := releaseAssetObjectKey("abcd"); got != "release-assets/abcd" {
		t.Fatalf("releaseAssetObjectKey = %q, want release-assets/abcd", got)
	}
}

func TestReleaseServiceDisabledGuards(t *testing.T) {
	svc := &Service{}
	if _, err := svc.CreateRelease(context.Background(), &corev1.CreateReleaseRequest{}); status.Code(err) != codes.Unavailable {
		t.Fatalf("CreateRelease without store = %v, want Unavailable", err)
	}
	if _, err := svc.GetRelease(context.Background(), &corev1.GetReleaseRequest{Id: "rel_1"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("GetRelease without store = %v, want Unavailable", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/releases/rel_1/assets/gs.tar.gz", nil)
	svc.ServeAssetHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ServeAssetHTTP without store = %d, want 503", rec.Code)
	}
}
