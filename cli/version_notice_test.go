package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/clientversion"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

func TestDeprecationNoticeUnaryInterceptorAndSink(t *testing.T) {
	ctx, sink := withDeprecationNoticeSink(context.Background())

	fakeInvoker := func(_ context.Context, _ string, _, _ any, _ *grpc.ClientConn, opts ...grpc.CallOption) error {
		for _, opt := range opts {
			if ho, ok := opt.(grpc.HeaderCallOption); ok && ho.HeaderAddr != nil {
				*ho.HeaderAddr = metadata.Pairs(
					clientversion.HeaderDeprecationNotice,
					"gs v0.4.5 is deprecated (recommended: v0.5.0 or newer). Run 'gs upgrade'.",
				)
			}
		}
		return nil
	}

	if err := deprecationNoticeUnaryInterceptor(ctx, "/gitslice.core.v1.SliceService/ListSlices", nil, nil, nil, fakeInvoker); err != nil {
		t.Fatalf("interceptor returned error: %v", err)
	}
	// A second notice in the same command does not overwrite or duplicate the first.
	secondInvoker := func(_ context.Context, _ string, _, _ any, _ *grpc.ClientConn, opts ...grpc.CallOption) error {
		for _, opt := range opts {
			if ho, ok := opt.(grpc.HeaderCallOption); ok && ho.HeaderAddr != nil {
				*ho.HeaderAddr = metadata.Pairs(clientversion.HeaderDeprecationNotice, "second warning")
			}
		}
		return nil
	}
	if err := deprecationNoticeUnaryInterceptor(ctx, "/gitslice.core.v1.SliceService/ListSlices", nil, nil, nil, secondInvoker); err != nil {
		t.Fatalf("second interceptor call returned error: %v", err)
	}

	var stderr bytes.Buffer
	r := Runner{Stderr: &stderr}
	sink.finish(r, []string{"status"})
	if !strings.Contains(stderr.String(), "warning: gs v0.4.5 is deprecated") {
		t.Fatalf("expected warning on stderr, got %q", stderr.String())
	}

	// Suppressed for --json, --quiet, and completion commands.
	for _, args := range [][]string{
		{"status", "--json"},
		{"status", "--quiet"},
		{"completion", "bash"},
	} {
		stderr.Reset()
		sink.finish(r, args)
		if stderr.Len() != 0 {
			t.Fatalf("expected no warning for %v, got %q", args, stderr.String())
		}
	}
}

func TestCLIUserAgentFormat(t *testing.T) {
	ua := cliUserAgent(clientversion.KindCLI)
	if !strings.HasPrefix(ua, "gitslice-cli/") {
		t.Fatalf("unexpected CLI user agent: %q", ua)
	}
	parsed := clientversion.ParseUserAgent(ua + " grpc-go/1.71.0")
	if parsed.Client != clientversion.KindCLI || parsed.OS == "" || parsed.Arch == "" {
		t.Fatalf("parsed user agent = %+v from %q", parsed, ua)
	}
}
