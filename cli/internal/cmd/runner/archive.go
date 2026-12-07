package runner

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func fetchAndExtractRunnerArchive(ctx context.Context, client *http.Client, baseURL, runToken, workRoot string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/automation-archive", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+runToken)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	defer gz.Close()
	const (
		maxArchiveFileBytes  int64 = 256 << 20
		maxArchiveTotalBytes int64 = 2 << 30
	)
	rootFS, err := os.OpenRoot(workRoot)
	if err != nil {
		return err
	}
	defer rootFS.Close()
	var totalExtracted int64
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeSymlink {
			continue
		}
		clean := path.Clean(strings.TrimPrefix(hdr.Name, "/"))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			continue
		}
		relOS := filepath.FromSlash(clean)
		if parent := filepath.Dir(relOS); parent != "." && parent != "" {
			if err := rootMkdirAll(rootFS, parent, 0o755); err != nil {
				return err
			}
		}
		if hdr.Typeflag == tar.TypeSymlink {
			target := strings.TrimSpace(hdr.Linkname)
			if target == "" || strings.HasPrefix(target, "/") {
				continue
			}
			resolved := path.Clean(path.Join(path.Dir(clean), target))
			if resolved == ".." || strings.HasPrefix(resolved, "../") {
				continue
			}
			_ = rootFS.Remove(relOS)
			dst := filepath.Join(workRoot, relOS)
			if parentReal, perr := filepath.EvalSymlinks(filepath.Dir(dst)); perr != nil {
				continue
			} else if realWorkRoot, rerr := filepath.EvalSymlinks(workRoot); rerr != nil {
				continue
			} else if relParent, relErr := filepath.Rel(realWorkRoot, parentReal); relErr != nil || relParent == ".." || strings.HasPrefix(relParent, ".."+string(os.PathSeparator)) {
				continue
			}
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		mode := os.FileMode(hdr.Mode & 0o777)
		if mode == 0 {
			mode = 0o644
		}
		_ = rootFS.Remove(relOS)
		f, err := rootFS.OpenFile(relOS, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(f, io.LimitReader(tr, maxArchiveFileBytes+1))
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written > maxArchiveFileBytes {
			return fmt.Errorf("archive entry %q exceeds %d MiB limit", clean, maxArchiveFileBytes>>20)
		}
		totalExtracted += written
		if totalExtracted > maxArchiveTotalBytes {
			return fmt.Errorf("extracted archive exceeds %d MiB limit", maxArchiveTotalBytes>>20)
		}
	}
}

func rootMkdirAll(root *os.Root, relDir string, perm os.FileMode) error {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(relDir)), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			if info, serr := root.Stat(cur); serr != nil || !info.IsDir() {
				return err
			}
		}
	}
	return nil
}
