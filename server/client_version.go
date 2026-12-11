package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/clientversion"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/analytics"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// ClientPolicyConfig controls server-side CLI version warnings and minimum
// version enforcement. Empty values disable enforcement.
type ClientPolicyConfig struct {
	// WarnCLIVersion emits deprecation warning headers to CLI/runner/mountd
	// clients older than this semver (GITSLICE_WARN_CLI_VERSION).
	WarnCLIVersion string
	// MinCLIVersion rejects CLI/runner/mountd clients older than this semver
	// with FailedPrecondition, exempting health and ReleaseService calls
	// (GITSLICE_MIN_CLI_VERSION).
	MinCLIVersion string
	// DeprecationMessage optionally appends custom context (such as a sunset
	// date or migration URL) to warning and rejection messages
	// (GITSLICE_CLI_DEPRECATION_MESSAGE).
	DeprecationMessage string
}

// Validate checks that any configured WarnCLIVersion / MinCLIVersion values
// are valid semver and that MinCLIVersion does not exceed WarnCLIVersion.
func (c ClientPolicyConfig) Validate() error {
	var minNorm, warnNorm string
	if raw := strings.TrimSpace(c.MinCLIVersion); raw != "" {
		norm, ok := clientversion.NormalizeSemver(raw)
		if !ok {
			return fmt.Errorf("invalid GITSLICE_MIN_CLI_VERSION %q: expected semver like v0.5.0", raw)
		}
		minNorm = norm
	}
	if raw := strings.TrimSpace(c.WarnCLIVersion); raw != "" {
		norm, ok := clientversion.NormalizeSemver(raw)
		if !ok {
			return fmt.Errorf("invalid GITSLICE_WARN_CLI_VERSION %q: expected semver like v0.5.0", raw)
		}
		warnNorm = norm
	}
	if minNorm != "" && warnNorm != "" {
		if cmp, ok := clientversion.CompareSemver(minNorm, warnNorm); ok && cmp > 0 {
			return fmt.Errorf("GITSLICE_MIN_CLI_VERSION (%s) cannot be newer than GITSLICE_WARN_CLI_VERSION (%s)", minNorm, warnNorm)
		}
	}
	return nil
}

func (c ClientPolicyConfig) enabled() bool {
	return strings.TrimSpace(c.MinCLIVersion) != "" || strings.TrimSpace(c.WarnCLIVersion) != ""
}

// isDeprecatedRPCMethod identifies server compatibility endpoints scheduled for
// retirement so Prometheus and PostHog can track remaining callers.
func isDeprecatedRPCMethod(method string) bool {
	return strings.HasPrefix(method, "/gitslice.core.v1.AgentService/")
}

// isVersionPolicyExemptMethod keeps health probes and self-upgrade endpoints
// reachable even when a CLI falls below MinCLIVersion.
func isVersionPolicyExemptMethod(method string) bool {
	return strings.HasPrefix(method, "/grpc.health.v1.Health/") ||
		strings.HasPrefix(method, "/gitslice.core.v1.ReleaseService/")
}

type versionPolicyAction string

const (
	versionPolicyAllow  versionPolicyAction = ""
	versionPolicyWarn   versionPolicyAction = "warn"
	versionPolicyReject versionPolicyAction = "reject"
)

type versionPolicyDecision struct {
	action  versionPolicyAction
	notice  string
	minVer  string
	warnVer string
	err     error
}

func evaluateClientVersionPolicy(cfg ClientPolicyConfig, info clientversion.Info, method string) versionPolicyDecision {
	if !cfg.enabled() || !info.IsCLI() || isVersionPolicyExemptMethod(method) {
		return versionPolicyDecision{action: versionPolicyAllow}
	}
	// Source / dev builds are never blocked or warned by release gates.
	if info.Version == clientversion.VersionDev {
		return versionPolicyDecision{action: versionPolicyAllow}
	}

	minVer, hasMin := clientversion.NormalizeSemver(cfg.MinCLIVersion)
	warnVer, hasWarn := clientversion.NormalizeSemver(cfg.WarnCLIVersion)
	extra := strings.TrimSpace(cfg.DeprecationMessage)

	isBelow := func(threshold string) bool {
		if info.Client == clientversion.KindLegacyGRPC || info.Version == clientversion.VersionLegacy || info.Version == clientversion.VersionUnknown {
			return true
		}
		cmp, ok := clientversion.CompareSemver(info.Version, threshold)
		return !ok || cmp < 0
	}

	clientLabel := formatClientVersionLabel(info)
	if hasMin && isBelow(minVer) {
		msg := fmt.Sprintf("%s is no longer supported (minimum required: %s). Run 'gs upgrade'.", clientLabel, minVer)
		if extra != "" {
			msg += " " + extra
		}
		return versionPolicyDecision{
			action:  versionPolicyReject,
			notice:  msg,
			minVer:  minVer,
			warnVer: warnVer,
			err:     status.Error(codes.FailedPrecondition, msg),
		}
	}
	if hasWarn && isBelow(warnVer) {
		msg := fmt.Sprintf("%s is deprecated (recommended: %s or newer). Run 'gs upgrade'.", clientLabel, warnVer)
		if extra != "" {
			msg += " " + extra
		}
		return versionPolicyDecision{
			action:  versionPolicyWarn,
			notice:  msg,
			minVer:  minVer,
			warnVer: warnVer,
		}
	}
	return versionPolicyDecision{action: versionPolicyAllow}
}

func formatClientVersionLabel(info clientversion.Info) string {
	if info.Client == clientversion.KindLegacyGRPC || info.Version == clientversion.VersionLegacy {
		return "legacy gs client"
	}
	if info.Version != "" && info.Version != clientversion.VersionUnknown {
		return fmt.Sprintf("gs %s", info.Version)
	}
	return "gs client"
}

func clientInfoFromGRPCContext(ctx context.Context) clientversion.Info {
	if existing, ok := clientversion.FromContext(ctx); ok {
		return existing
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("user-agent"); len(vals) > 0 {
			return clientversion.ParseUserAgent(strings.Join(vals, " "))
		}
	}
	return clientversion.Info{Client: clientversion.KindOther, Version: clientversion.VersionUnknown}
}

func clientInfoFromHTTPHeader(h http.Header) clientversion.Info {
	if h == nil {
		return clientversion.Info{Client: clientversion.KindOther, Version: clientversion.VersionUnknown}
	}
	return clientversion.ParseUserAgent(h.Get("User-Agent"))
}

func clientInfoUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		ci := clientInfoFromGRPCContext(ctx)
		return handler(clientversion.WithContext(ctx, ci), req)
	}
}

func clientInfoStreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		ci := clientInfoFromGRPCContext(stream.Context())
		return handler(srv, &contextServerStream{
			ServerStream: stream,
			ctx:          clientversion.WithContext(stream.Context(), ci),
		})
	}
}

func versionPolicyHeaders(d versionPolicyDecision) metadata.MD {
	pairs := make([]string, 0, 6)
	if d.notice != "" {
		pairs = append(pairs, clientversion.HeaderDeprecationNotice, d.notice)
	}
	if d.minVer != "" {
		pairs = append(pairs, clientversion.HeaderMinCLIVersion, d.minVer)
	}
	if d.warnVer != "" {
		pairs = append(pairs, clientversion.HeaderWarnCLIVersion, d.warnVer)
	}
	if len(pairs) == 0 {
		return nil
	}
	return metadata.Pairs(pairs...)
}

func versionPolicyUnaryInterceptor(cfg ClientPolicyConfig) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !cfg.enabled() {
			return handler(ctx, req)
		}
		ci := clientInfoFromGRPCContext(ctx)
		decision := evaluateClientVersionPolicy(cfg, ci, info.FullMethod)
		switch decision.action {
		case versionPolicyReject:
			recordClientVersionPolicy("reject", ci)
			if md := versionPolicyHeaders(decision); md != nil {
				_ = grpc.SetHeader(ctx, md)
			}
			return nil, decision.err
		case versionPolicyWarn:
			recordClientVersionPolicy("warn", ci)
			if md := versionPolicyHeaders(decision); md != nil {
				_ = grpc.SetHeader(ctx, md)
			}
		}
		return handler(ctx, req)
	}
}

func versionPolicyStreamInterceptor(cfg ClientPolicyConfig) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !cfg.enabled() {
			return handler(srv, stream)
		}
		ci := clientInfoFromGRPCContext(stream.Context())
		decision := evaluateClientVersionPolicy(cfg, ci, info.FullMethod)
		switch decision.action {
		case versionPolicyReject:
			recordClientVersionPolicy("reject", ci)
			if md := versionPolicyHeaders(decision); md != nil {
				_ = stream.SetHeader(md)
			}
			return decision.err
		case versionPolicyWarn:
			recordClientVersionPolicy("warn", ci)
			if md := versionPolicyHeaders(decision); md != nil {
				_ = stream.SetHeader(md)
			}
		}
		return handler(srv, stream)
	}
}

const (
	clientActivityWindow     = time.Hour
	clientActivityMaxEntries = 50000
)

type clientActivityKey struct {
	subjectID string
	client    string
	version   string
	method    string // empty for general client_active heartbeat; non-empty for deprecated RPCs
}

// clientActivityTracker debounces per-subject CLI version heartbeats and
// deprecated-RPC calls sent to PostHog so active-user version tracking stays
// accurate without flooding PostHog on every RPC.
type clientActivityTracker struct {
	tracker analytics.Client
	now     func() time.Time
	window  time.Duration

	mu   sync.Mutex
	seen map[clientActivityKey]time.Time
}

func newClientActivityTracker(tracker analytics.Client) *clientActivityTracker {
	if tracker == nil {
		return nil
	}
	return &clientActivityTracker{
		tracker: tracker,
		now:     time.Now,
		window:  clientActivityWindow,
		seen:    make(map[clientActivityKey]time.Time),
	}
}

func (t *clientActivityTracker) shouldEmit(key clientActivityKey) bool {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if prev, ok := t.seen[key]; ok && now.Sub(prev) < t.window {
		return false
	}
	if len(t.seen) >= clientActivityMaxEntries {
		// Evict expired entries first; if still at cap, reset to bound memory.
		for k, ts := range t.seen {
			if now.Sub(ts) >= t.window {
				delete(t.seen, k)
			}
		}
		if len(t.seen) >= clientActivityMaxEntries {
			clear(t.seen)
		}
	}
	t.seen[key] = now
	return true
}

func (t *clientActivityTracker) observe(ctx context.Context, method string) {
	if t == nil || t.tracker == nil {
		return
	}
	subjectID, ok := authctx.SubjectID(ctx)
	if !ok || subjectID == "" {
		return
	}
	info := clientInfoFromGRPCContext(ctx)
	if !info.IsCLI() {
		return
	}

	if t.shouldEmit(clientActivityKey{
		subjectID: subjectID,
		client:    info.Client,
		version:   info.Version,
	}) {
		props := map[string]any{
			analytics.PropClientName:    info.Client,
			analytics.PropClientVersion: info.Version,
		}
		if info.OS != "" {
			props[analytics.PropClientOS] = info.OS
		}
		if info.Arch != "" {
			props[analytics.PropClientArch] = info.Arch
		}
		t.tracker.Capture(ctx, analytics.Event{
			Name:       analytics.EventClientActive,
			DistinctID: subjectID,
			Props:      props,
		})
		idProps := map[string]any{
			"last_cli_client":  info.Client,
			"last_cli_version": info.Version,
		}
		if info.OS != "" {
			idProps["last_cli_os"] = info.OS
		}
		if info.Arch != "" {
			idProps["last_cli_arch"] = info.Arch
		}
		t.tracker.Identify(ctx, subjectID, idProps)
	}

	if isDeprecatedRPCMethod(method) && t.shouldEmit(clientActivityKey{
		subjectID: subjectID,
		client:    info.Client,
		version:   info.Version,
		method:    method,
	}) {
		props := map[string]any{
			analytics.PropMethod:        method,
			analytics.PropClientName:    info.Client,
			analytics.PropClientVersion: info.Version,
		}
		if info.OS != "" {
			props[analytics.PropClientOS] = info.OS
		}
		if info.Arch != "" {
			props[analytics.PropClientArch] = info.Arch
		}
		t.tracker.Capture(ctx, analytics.Event{
			Name:       analytics.EventDeprecatedRPCCalled,
			DistinctID: subjectID,
			Props:      props,
		})
	}
}

func clientAnalyticsUnaryInterceptor(tracker *clientActivityTracker) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		tracker.observe(ctx, info.FullMethod)
		return handler(ctx, req)
	}
}

func clientAnalyticsStreamInterceptor(tracker *clientActivityTracker) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		tracker.observe(stream.Context(), info.FullMethod)
		return handler(srv, stream)
	}
}
