package service

import (
	"context"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/clientversion"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/runnerhub"
)

const (
	// cliReleaseCacheTTL bounds how long the server reuses an on-demand lookup
	// of the latest published gitslice/cli release when no new release event
	// has arrived. Release publish events update the cache immediately.
	cliReleaseCacheTTL = 10 * time.Minute

	cliReleaseAccountName = "gitslice"
	cliReleaseSliceName   = "cli"
	cliReleaseChecksums   = "checksums.txt"

	// HeaderLatestCLIVersion advertises the newest published gs CLI tag on
	// HTTP runner claim responses so standalone pollers learn about updates
	// without separate release polling.
	HeaderLatestCLIVersion = "X-Gitslice-Latest-CLI-Version"
)

type standbyDaemonState struct {
	version string
	until   time.Time
}

func (s *RunnerService) registerEventsConn(conn *runnerhub.DaemonConn) {
	if s == nil || conn == nil {
		return
	}
	s.eventsConnsMu.Lock()
	if s.eventsConns == nil {
		s.eventsConns = map[*runnerhub.DaemonConn]struct{}{}
	}
	s.eventsConns[conn] = struct{}{}
	s.eventsConnsMu.Unlock()
}

func (s *RunnerService) unregisterEventsConn(conn *runnerhub.DaemonConn) {
	if s == nil || conn == nil {
		return
	}
	s.eventsConnsMu.Lock()
	delete(s.eventsConns, conn)
	s.eventsConnsMu.Unlock()
}

func (s *RunnerService) broadcastEventsOnly(msg *corev1.ServerMessage) int {
	if s == nil || msg == nil {
		return 0
	}
	s.eventsConnsMu.Lock()
	targets := make([]*runnerhub.DaemonConn, 0, len(s.eventsConns))
	for conn := range s.eventsConns {
		targets = append(targets, conn)
	}
	s.eventsConnsMu.Unlock()
	sent := 0
	for _, conn := range targets {
		if conn.TrySend(msg) {
			sent++
		}
	}
	return sent
}

func (s *RunnerService) trackStandbyDaemon(daemonID, version string, until time.Time) {
	daemonID = strings.TrimSpace(daemonID)
	if s == nil || daemonID == "" {
		return
	}
	now := time.Now()
	s.standbyMu.Lock()
	if s.standbyDaemons == nil {
		s.standbyDaemons = map[string]standbyDaemonState{}
	}
	if len(s.standbyDaemons) >= 1024 {
		for id, st := range s.standbyDaemons {
			if !st.until.IsZero() && now.After(st.until) {
				delete(s.standbyDaemons, id)
			}
		}
	}
	s.standbyDaemons[daemonID] = standbyDaemonState{
		version: strings.TrimSpace(version),
		until:   until,
	}
	s.standbyMu.Unlock()
}

func (s *RunnerService) untrackStandbyDaemon(daemonID string) {
	daemonID = strings.TrimSpace(daemonID)
	if s == nil || daemonID == "" {
		return
	}
	s.standbyMu.Lock()
	delete(s.standbyDaemons, daemonID)
	s.standbyMu.Unlock()
}

func normalizeStableCLITag(raw string) (string, bool) {
	norm, ok := clientversion.NormalizeSemver(strings.TrimSpace(raw))
	if !ok || strings.Contains(norm, "-") {
		return "", false
	}
	return norm, true
}

func isCLIVersionOlder(current, latest string) bool {
	normLatest, ok := normalizeStableCLITag(latest)
	if !ok {
		return false
	}
	normCur, ok := clientversion.NormalizeSemver(strings.TrimSpace(current))
	if !ok {
		// Dev or unknown builds do not auto-upgrade by default; avoid waking
		// dev runners needlessly via doorbell.
		return false
	}
	cmp, ok := clientversion.CompareSemver(normCur, normLatest)
	return ok && cmp < 0
}

func (s *RunnerService) recordLatestCLIVersion(tag string) (string, bool) {
	norm, ok := normalizeStableCLITag(tag)
	if !ok {
		return "", false
	}
	now := time.Now()
	s.cliUpdateMu.Lock()
	defer s.cliUpdateMu.Unlock()
	if s.latestCLIVersion != "" {
		if cmp, ok := clientversion.CompareSemver(norm, s.latestCLIVersion); ok && cmp <= 0 {
			s.latestCLICheckedAt = now
			return s.latestCLIVersion, false
		}
	}
	s.latestCLIVersion = norm
	s.latestCLICheckedAt = now
	return norm, true
}

// cachedLatestCLIVersion returns the in-memory cached CLI release tag without
// touching storage (safe on the scale-to-zero idle fast path).
func (s *RunnerService) cachedLatestCLIVersion() string {
	if s == nil {
		return ""
	}
	s.cliUpdateMu.RLock()
	defer s.cliUpdateMu.RUnlock()
	return s.latestCLIVersion
}

// LatestCLIVersion returns the newest published stable gs CLI release tag
// known to this server. It serves from an in-memory cache populated by release
// publish events and lazily refreshed on runner connect/poll when expired
// (never on a background timer, preserving scale-to-zero idle behavior).
func (s *RunnerService) LatestCLIVersion(ctx context.Context) string {
	if s == nil {
		return ""
	}
	s.cliUpdateMu.RLock()
	cached := s.latestCLIVersion
	checkedAt := s.latestCLICheckedAt
	s.cliUpdateMu.RUnlock()
	if !checkedAt.IsZero() && time.Since(checkedAt) < cliReleaseCacheTTL {
		return cached
	}
	if s.gate != nil && !s.gate.Awake() {
		return cached
	}
	if s.Releases == nil || s.Slices == nil {
		return cached
	}

	slice, err := s.Slices.Resolve(ctx, &corev1.SliceRef{
		Account: cliReleaseAccountName,
		Slice:   cliReleaseSliceName,
	})
	now := time.Now()
	if err != nil || slice == nil {
		s.cliUpdateMu.Lock()
		s.latestCLICheckedAt = now
		latest := s.latestCLIVersion
		s.cliUpdateMu.Unlock()
		return latest
	}
	releases, err := s.Releases.ListReleases(ctx, slice.GetId(), false, 10)
	if err != nil {
		return cached
	}

	best := ""
	for _, rel := range releases {
		if rel == nil || rel.GetDraft() || rel.GetPrerelease() {
			continue
		}
		norm, ok := normalizeStableCLITag(rel.GetTagName())
		if !ok {
			continue
		}
		hasChecksums := false
		for _, a := range rel.GetAssets() {
			if a != nil && strings.EqualFold(strings.TrimSpace(a.GetName()), cliReleaseChecksums) {
				hasChecksums = true
				break
			}
		}
		if !hasChecksums {
			continue
		}
		if best == "" {
			best = norm
		} else if cmp, ok := clientversion.CompareSemver(norm, best); ok && cmp > 0 {
			best = norm
		}
	}

	s.cliUpdateMu.Lock()
	defer s.cliUpdateMu.Unlock()
	s.latestCLICheckedAt = now
	if best != "" {
		if s.latestCLIVersion == "" {
			s.latestCLIVersion = best
		} else if cmp, ok := clientversion.CompareSemver(best, s.latestCLIVersion); ok && cmp > 0 {
			s.latestCLIVersion = best
		}
	}
	return s.latestCLIVersion
}

// NotifyCLIReleaseReady caches a newly published stable gs CLI release tag,
// pushes CliUpdateAvailable immediately over all live Connect streams,
// broadcasts to peer replicas over clusterbus, and wakes doorbell-standby
// runners running an older version so they upgrade as soon as they are idle.
func (s *RunnerService) NotifyCLIReleaseReady(ctx context.Context, tag string) {
	if s == nil {
		return
	}
	norm, advanced := s.recordLatestCLIVersion(tag)
	if norm == "" || !advanced {
		return
	}
	s.broadcastCLIUpdateLocal(norm)
	publishClusterSignal(ctx, s.bus, clusterbus.Signal{
		Kind:   clusterbus.KindCLIReleaseReady,
		Target: norm,
	})
	s.wakeStandbyRunnersForCLIUpdate(ctx, norm)
}

func (s *RunnerService) handleCLIReleaseReadySignal(ctx context.Context, tag string) {
	if s == nil {
		return
	}
	norm, advanced := s.recordLatestCLIVersion(tag)
	if norm == "" || !advanced {
		return
	}
	s.broadcastCLIUpdateLocal(norm)
	s.wakeStandbyRunnersForCLIUpdate(ctx, norm)
}

func (s *RunnerService) broadcastCLIUpdateLocal(tag string) {
	msg := &corev1.ServerMessage{
		Payload: &corev1.ServerMessage_CliUpdateAvailable{
			CliUpdateAvailable: &corev1.CliUpdateAvailable{
				LatestVersion: tag,
			},
		},
	}
	if s.hub != nil {
		s.hub.Broadcast(msg)
	}
	s.broadcastEventsOnly(msg)
}

func (s *RunnerService) wakeStandbyRunnersForCLIUpdate(ctx context.Context, latestTag string) {
	if s == nil || s.doorbell == nil {
		return
	}
	now := time.Now()
	s.standbyMu.Lock()
	var wakeIDs []string
	for id, st := range s.standbyDaemons {
		if !st.until.IsZero() && now.After(st.until) {
			delete(s.standbyDaemons, id)
			continue
		}
		if s.hub != nil && len(s.hub.Conns(id)) > 0 {
			delete(s.standbyDaemons, id)
			continue
		}
		if !isCLIVersionOlder(st.version, latestTag) {
			continue
		}
		wakeIDs = append(wakeIDs, id)
	}
	s.standbyMu.Unlock()

	for _, daemonID := range wakeIDs {
		s.ringDaemon(ctx, daemonID, 0)
	}
}
