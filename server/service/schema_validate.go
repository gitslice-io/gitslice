package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxSchemaValidateBlobBytes = 16 << 20 // 16 MiB

// validateChangesetFileSchemas enforces any governing schemas rules from
// .gitslice/config.yaml (falling back to legacy .gitslice/schemas.yaml) for
// every file added or updated in cs's current patchset. Changesets modifying
// .gitslice/config.yaml or .gitslice/schemas.yaml themselves are also parsed
// so malformed schema configs cannot land.
func (s *ChangesetService) validateChangesetFileSchemas(ctx context.Context, cs *corev1.Changeset, headCommitID string) error {
	if s == nil || s.Repository == nil || s.ObjectStore == nil || cs == nil {
		return nil
	}
	ps := currentPatchset(cs)
	if ps == nil || len(ps.GetFileEdits()) == 0 {
		return nil
	}
	account := strings.TrimSpace(cs.GetAuthoringSlice().GetAccount())
	if account == "" {
		return nil
	}
	accountRoot := "/" + account

	// Index edits by canonical path so newly added schemas/rules in the same
	// changeset are honored immediately.
	editsByPath := make(map[string]*corev1.FileEdit, len(ps.GetFileEdits()))
	for _, edit := range ps.GetFileEdits() {
		if edit == nil {
			continue
		}
		p := path.Clean(strings.TrimSpace(edit.GetPath()))
		if p != "" && strings.HasPrefix(p, "/") {
			editsByPath[p] = edit
		}
	}

	var rootTreeID string
	if strings.TrimSpace(headCommitID) != "" {
		if tid, err := s.Repository.RootTreeForCommit(ctx, headCommitID); err == nil {
			rootTreeID = tid
		}
	}

	blobBytesCache := make(map[string][]byte)
	readOverlayFile := func(repoPath string) ([]byte, bool, error) {
		p := path.Clean(repoPath)
		if data, ok := blobBytesCache[p]; ok {
			return data, data != nil, nil
		}
		if edit, ok := editsByPath[p]; ok {
			if strings.EqualFold(edit.GetOp(), "delete") {
				blobBytesCache[p] = nil
				return nil, false, nil
			}
			data, err := s.readBlobContent(ctx, edit.GetBlobId(), edit.GetContentHash())
			if err != nil {
				return nil, false, err
			}
			blobBytesCache[p] = data
			return data, true, nil
		}
		if rootTreeID == "" {
			blobBytesCache[p] = nil
			return nil, false, nil
		}
		fe, err := s.Repository.GetFileAtTree(ctx, rootTreeID, p)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				blobBytesCache[p] = nil
				return nil, false, nil
			}
			return nil, false, err
		}
		data, err := s.readBlobContent(ctx, fe.BlobID, fe.ContentHash)
		if err != nil {
			return nil, false, err
		}
		blobBytesCache[p] = data
		return data, true, nil
	}

	type cachedSchemaCfg struct {
		cfg     *fileschema.Config
		cfgPath string
	}
	cfgCache := make(map[string]cachedSchemaCfg)
	loadSchemasAt := func(folder string) (*fileschema.Config, string, error) {
		if cached, seen := cfgCache[folder]; seen {
			return cached.cfg, cached.cfgPath, nil
		}
		unifiedPath := strings.TrimRight(folder, "/") + "/" + gitslicecfg.UnifiedConfigPath
		if raw, ok, err := readOverlayFile(unifiedPath); err != nil {
			return nil, "", err
		} else if ok {
			cfg, present, perr := fileschema.ParseUnifiedConfig(raw)
			if perr != nil {
				return nil, "", fmt.Errorf("%s: %w", unifiedPath, perr)
			}
			if present && cfg != nil {
				cfgCache[folder] = cachedSchemaCfg{cfg: cfg, cfgPath: unifiedPath}
				return cfg, unifiedPath, nil
			}
		}
		cfgPath := strings.TrimRight(folder, "/") + "/" + fileschema.ConfigPath
		raw, ok, err := readOverlayFile(cfgPath)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			cfgCache[folder] = cachedSchemaCfg{}
			return nil, "", nil
		}
		cfg, perr := fileschema.ParseConfig(raw)
		if perr != nil {
			return nil, "", fmt.Errorf("%s: %w", cfgPath, perr)
		}
		cfgCache[folder] = cachedSchemaCfg{cfg: cfg, cfgPath: cfgPath}
		return cfg, cfgPath, nil
	}

	var violations []fileschema.Violation
	for _, edit := range ps.GetFileEdits() {
		if edit == nil {
			continue
		}
		op := strings.ToLower(strings.TrimSpace(edit.GetOp()))
		if op == "delete" || op == "mkdir" {
			continue
		}
		p := path.Clean(strings.TrimSpace(edit.GetPath()))
		if p == "" || !strings.HasPrefix(p, "/") {
			continue
		}

		// If this edit modifies .gitslice/config.yaml or .gitslice/schemas.yaml, validate its schema syntax.
		if fileschema.IsConfigPath(p) {
			raw, ok, err := readOverlayFile(p)
			if err != nil {
				return grpcError(err)
			}
			if ok {
				if _, _, perr := fileschema.ParseFile(p, raw); perr != nil {
					return status.Errorf(codes.FailedPrecondition, "invalid %s: %v", p, perr)
				}
			}
			continue
		}
		// Skip internal .gitslice/* files from user data schema rules.
		if strings.Contains(p, "/.gitslice/") {
			continue
		}

		// Walk ancestor folders up to accountRoot collecting matching schema rules.
		for dir := path.Dir(p); strings.HasPrefix(dir, accountRoot); dir = path.Dir(dir) {
			cfg, sourceCfgPath, err := loadSchemasAt(dir)
			if err != nil {
				return status.Errorf(codes.FailedPrecondition, "file schema config error: %v", err)
			}
			if cfg != nil {
				rel := strings.TrimPrefix(p, strings.TrimRight(dir, "/")+"/")
				rules := cfg.MatchingRules(rel)
				if len(rules) > 0 {
					content, ok, err := readOverlayFile(p)
					if err != nil {
						return grpcError(err)
					}
					if ok {
						for _, rule := range rules {
							schemaRef := rule.Schema
							if schemaRef == "" {
								schemaRef = rule.FrontmatterSchema
							}
							schemaPath, serr := fileschema.ResolveConfinedSchemaPath(dir, schemaRef)
							if serr != nil {
								return status.Errorf(codes.FailedPrecondition, "invalid file schema path in %s: %v", sourceCfgPath, serr)
							}
							schemaBytes, sok, serr := readOverlayFile(schemaPath)
							if serr != nil {
								return grpcError(serr)
							}
							if !sok {
								return status.Errorf(codes.FailedPrecondition, "file schema %s referenced by %s not found", schemaPath, sourceCfgPath)
							}
							violations = append(violations, fileschema.ValidateFile(rule, schemaBytes, p, content)...)
						}
					}
				}
			}
			if dir == accountRoot || dir == "/" || dir == "." {
				break
			}
		}
	}

	if len(violations) == 0 {
		return nil
	}
	var lines []string
	maxShow := 10
	for i, v := range violations {
		if i >= maxShow {
			lines = append(lines, fmt.Sprintf("... and %d more schema violation(s)", len(violations)-maxShow))
			break
		}
		lines = append(lines, v.Error())
	}
	return status.Errorf(codes.FailedPrecondition, "file schema validation failed:\n  %s", strings.Join(lines, "\n  "))
}

func (s *ChangesetService) readBlobContent(ctx context.Context, blobID, contentHash string) ([]byte, error) {
	if s.Blobs != nil && strings.TrimSpace(blobID) != "" {
		rec, err := s.Blobs.GetByID(ctx, blobID)
		if err == nil && rec != nil {
			loc := rec.GetStorageLocation()
			if loc == "" && rec.GetContentHash() != "" {
				loc = objectstore.BlobKey(rec.GetContentHash())
			}
			if loc != "" {
				rc, oerr := s.ObjectStore.Get(ctx, loc, 0, 0)
				if oerr == nil {
					defer rc.Close()
					return readBoundedBlob(rc)
				}
			}
		}
	}
	if strings.TrimSpace(contentHash) != "" {
		rc, oerr := s.ObjectStore.Get(ctx, objectstore.BlobKey(strings.TrimSpace(contentHash)), 0, 0)
		if oerr == nil {
			defer rc.Close()
			return readBoundedBlob(rc)
		}
	}
	return nil, fmt.Errorf("%w: blob %s not found", storage.ErrNotFound, blobID)
}

func readBoundedBlob(rc io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(rc, maxSchemaValidateBlobBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSchemaValidateBlobBytes {
		return nil, fmt.Errorf("file exceeds maximum schema validation size (%d bytes)", maxSchemaValidateBlobBytes)
	}
	return data, nil
}
