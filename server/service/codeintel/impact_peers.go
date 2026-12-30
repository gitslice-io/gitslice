package codeintel

import (
	"context"
	"fmt"
	"sort"
	"strings"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
)

type analyzedSymbolRefs struct {
	symbol         *corev1.ImpactChangedSymbol
	authorizedRefs []internalcodeintel.SymbolLocation
	precision      string
}

// collectPeerSemanticConflicts intersects authorized peer open-draft affected
// paths in the SAME authoring slice against authorized base-reference paths of
// deleted or signature-changed symbols. Requires authentication and skips
// terminal changesets.
func (s *Service) collectPeerSemanticConflicts(
	ctx context.Context,
	tgt *impactTarget,
	symRefs []analyzedSymbolRefs,
) (conflicts []*corev1.ImpactSemanticConflict, truncated bool, limitation string) {
	if tgt == nil || tgt.changeset == nil || tgt.slice == nil || s.Changesets == nil {
		return nil, false, ""
	}
	st := strings.TrimSpace(tgt.changeset.GetStatus())
	if st == "submitted" || st == "abandoned" {
		return nil, false, ""
	}
	if strings.TrimSpace(tgt.subjectID) == "" {
		return nil, false, "peer open-changeset conflict check requires authentication"
	}

	type refCandidate struct {
		symbolName   string
		scipSymbol   string
		changeKind   string
		defPath      string
		refLine      int32
		precision    string
		visibility   string
		conflictKind string
	}

	// Build refPath -> candidate symbols for deleted / signature_changed declarations.
	byRefPath := make(map[string][]refCandidate)
	for _, sr := range symRefs {
		sym := sr.symbol
		if sym == nil {
			continue
		}
		ck := sym.GetChangeKind()
		if ck != internalcodeintel.ChangeDeleted && ck != internalcodeintel.ChangeSignatureChanged {
			continue
		}
		kind := "peer_touches_referencing_file"
		if ck == internalcodeintel.ChangeDeleted {
			kind = "deleted_symbol_referenced_by_peer"
		}
		seenRefPath := make(map[string]struct{})
		for _, loc := range sr.authorizedRefs {
			if loc.Path == "" || loc.Path == sym.GetPath() {
				continue
			}
			if _, dup := seenRefPath[loc.Path]; dup {
				continue
			}
			seenRefPath[loc.Path] = struct{}{}
			byRefPath[loc.Path] = append(byRefPath[loc.Path], refCandidate{
				symbolName:   sym.GetName(),
				scipSymbol:   sym.GetScipSymbol(),
				changeKind:   ck,
				defPath:      sym.GetPath(),
				refLine:      loc.StartLine,
				precision:    sr.precision,
				visibility:   sym.GetVisibility(),
				conflictKind: kind,
			})
		}
	}
	if len(byRefPath) == 0 {
		return nil, false, ""
	}

	peers, nextToken, err := s.Changesets.List(ctx, storage.ChangesetListFilter{
		Slice:    tgt.slice.GetRef(),
		Statuses: []string{"draft"},
		Limit:    maxImpactPeerListLimit,
		Summary:  true,
	})
	if err != nil {
		return nil, false, "peer open-changeset listing unavailable"
	}
	truncated = strings.TrimSpace(nextToken) != "" || len(peers) >= maxImpactPeerListLimit

	excludeIDs := map[string]bool{
		tgt.changeset.GetId(): true,
	}
	if parentID := strings.TrimSpace(tgt.changeset.GetParentChangesetId()); parentID != "" {
		excludeIDs[parentID] = true
	}

	// Collect peer author subject IDs for batch username resolution.
	var authorIDs []string
	for _, peer := range peers {
		if peer != nil && !excludeIDs[peer.GetId()] && strings.TrimSpace(peer.GetAuthor()) != "" {
			authorIDs = append(authorIDs, strings.TrimSpace(peer.GetAuthor()))
		}
	}
	usernames := make(map[string]string)
	if s.Auth != nil && len(authorIDs) > 0 {
		if resolved, uerr := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, svckit.UniqueNonEmptyStrings(authorIDs...)...); uerr == nil {
			usernames = resolved
		}
	}

	type dedupKey struct {
		peerID  string
		kind    string
		symKey  string
		defPath string
		refPath string
	}
	seen := make(map[dedupKey]struct{})

	for _, peer := range peers {
		if peer == nil || excludeIDs[peer.GetId()] {
			continue
		}
		storage.PopulateChangesetHandles(peer)
		authorLabel := strings.TrimSpace(peer.GetAuthor())
		if u := usernames[authorLabel]; u != "" {
			authorLabel = u
		}
		for _, peerPath := range peer.GetAffectedPaths() {
			if svckit.EnsureRepositoryPathInSlice(tgt.slice, peerPath) != nil {
				continue
			}
			cands := byRefPath[peerPath]
			for _, c := range cands {
				symKey := c.scipSymbol
				if symKey == "" {
					symKey = c.defPath + "#" + c.symbolName
				}
				dk := dedupKey{
					peerID:  peer.GetId(),
					kind:    c.conflictKind,
					symKey:  symKey,
					defPath: c.defPath,
					refPath: peerPath,
				}
				if _, dup := seen[dk]; dup {
					continue
				}
				seen[dk] = struct{}{}

				severity := "medium"
				if c.changeKind == internalcodeintel.ChangeDeleted && (c.precision == precisionPrecise || c.precision == precisionPreciseMapped) {
					severity = "high"
				}
				actionDesc := "signature changed"
				if c.changeKind == internalcodeintel.ChangeDeleted {
					actionDesc = "deleted"
				}
				summary := fmt.Sprintf("%s %s in %s; peer touches referencing file %s:%d",
					c.symbolName, actionDesc, c.defPath, peerPath, c.refLine)
				conflicts = append(conflicts, &corev1.ImpactSemanticConflict{
					Kind:                c.conflictKind,
					Severity:            severity,
					EvidenceLevel:       "file_overlap",
					PeerChangesetId:     peer.GetId(),
					PeerChangesetHandle: peer.GetHandle(),
					PeerPatchsetId:      peer.GetCurrentPatchsetId(),
					PeerChangesetTitle:  peer.GetTitle(),
					PeerAuthor:          authorLabel,
					SymbolName:          c.symbolName,
					ScipSymbol:          c.scipSymbol,
					DefinitionPath:      c.defPath,
					ReferencePath:       peerPath,
					ReferenceLine:       c.refLine,
					Precision:           c.precision,
					Summary:             summary,
				})
			}
		}
	}

	sort.Slice(conflicts, func(i, j int) bool {
		si, sj := internalcodeintel.SeverityRank(conflicts[i].GetSeverity()), internalcodeintel.SeverityRank(conflicts[j].GetSeverity())
		if si != sj {
			return si < sj
		}
		pi, pj := internalcodeintel.PrecisionRank(conflicts[i].GetPrecision()), internalcodeintel.PrecisionRank(conflicts[j].GetPrecision())
		if pi != pj {
			return pi < pj
		}
		if conflicts[i].GetPeerChangesetId() != conflicts[j].GetPeerChangesetId() {
			return conflicts[i].GetPeerChangesetId() < conflicts[j].GetPeerChangesetId()
		}
		if conflicts[i].GetSymbolName() != conflicts[j].GetSymbolName() {
			return conflicts[i].GetSymbolName() < conflicts[j].GetSymbolName()
		}
		return conflicts[i].GetReferencePath() < conflicts[j].GetReferencePath()
	})
	if len(conflicts) > maxImpactSemanticConflicts {
		conflicts = conflicts[:maxImpactSemanticConflicts]
	}
	return conflicts, truncated, ""
}
