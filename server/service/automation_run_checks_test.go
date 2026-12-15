package service

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestValidateCheckDetailsURL(t *testing.T) {
	validCases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"https://ci.example.com/builds/123?tab=logs#L10", "https://ci.example.com/builds/123?tab=logs#L10"},
		{"http://localhost:8080/runs/42", "http://localhost:8080/runs/42"},
		{"  https://gitslice.io/cs/abc  ", "https://gitslice.io/cs/abc"},
	}
	for _, tc := range validCases {
		got, err := validateCheckDetailsURL(tc.in)
		if err != nil {
			t.Errorf("validateCheckDetailsURL(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("validateCheckDetailsURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalidCases := []string{
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"ftp://ci.example.com/logs",
		"https://",
		"http://",
		"https:///missing-host",
		"https://user:pass@ci.example.com/builds/1",
		"https://ci.example.com/builds/1\r\nX-Injected: 1",
		"https://ci.example.com/" + strings.Repeat("a", maxTriggerDetailsURLBytes),
	}
	for _, raw := range invalidCases {
		if got, err := validateCheckDetailsURL(raw); status.Code(err) != codes.InvalidArgument {
			t.Errorf("validateCheckDetailsURL(%q) = (%q, %v), want codes.InvalidArgument", raw, got, err)
		}
	}
}
