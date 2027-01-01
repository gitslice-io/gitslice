// Package gitimport implements Git CLI execution, bare clone caching, tree
// snapshot/delta reading, and streaming blob upload resilience for repository
// imports.
package gitimport

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	// MaxBlobBytes bounds any single imported git blob.
	MaxBlobBytes int64 = 100 << 20 // GitHub refuses files over 100 MiB, so any GitHub repository fits
	// MaxCommitBytes is the safety ceiling per commit; blobs are streamed in bounded batches.
	MaxCommitBytes int64 = 4 << 30
	// MaxBlobBatchBytes bounds uncompressed blob payloads buffered in one upload batch.
	MaxBlobBatchBytes int64 = 32 << 20
	// MaxBlobBatchCount bounds unique blobs buffered in one upload batch.
	MaxBlobBatchCount = 512
)

// ParseDiffNameStatus parses `git diff-tree -r -z --name-status --find-renames` output
// into sorted deleted and upserted git paths.
func ParseDiffNameStatus(raw []byte) ([]string, []string, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	tokens := bytes.Split(raw, []byte{0})
	deletedSet := map[string]struct{}{}
	upsertSet := map[string]struct{}{}
	for i := 0; i < len(tokens); {
		if len(tokens[i]) == 0 {
			i++
			continue
		}
		statusValue := string(tokens[i])
		i++
		statusKind := statusValue[0]
		switch statusKind {
		case 'A', 'C', 'M', 'T':
			if i >= len(tokens) {
				return nil, nil, fmt.Errorf("malformed git diff status %q", statusValue)
			}
			pathText := string(tokens[i])
			i++
			upsertSet[pathText] = struct{}{}
		case 'D':
			if i >= len(tokens) {
				return nil, nil, fmt.Errorf("malformed git diff status %q", statusValue)
			}
			pathText := string(tokens[i])
			i++
			deletedSet[pathText] = struct{}{}
		case 'R':
			if i+1 >= len(tokens) {
				return nil, nil, fmt.Errorf("malformed git rename status %q", statusValue)
			}
			oldPath := string(tokens[i])
			newPath := string(tokens[i+1])
			i += 2
			deletedSet[oldPath] = struct{}{}
			upsertSet[newPath] = struct{}{}
		default:
			return nil, nil, fmt.Errorf("unsupported git diff status %q", statusValue)
		}
	}
	deleted := make([]string, 0, len(deletedSet))
	for p := range deletedSet {
		if _, upserted := upsertSet[p]; upserted {
			continue
		}
		deleted = append(deleted, p)
	}
	upserts := make([]string, 0, len(upsertSet))
	for p := range upsertSet {
		upserts = append(upserts, p)
	}
	sort.Strings(deleted)
	sort.Strings(upserts)
	return deleted, upserts, nil
}

// FilesMetadataAtPaths lists ls-tree metadata for specific gitPaths at commitID.
func FilesMetadataAtPaths(ctx context.Context, repoDir, commitID, mountPath string, gitPaths []string) (Snapshot, []string, error) {
	snapshot := Snapshot{}
	if len(gitPaths) == 0 {
		return snapshot, nil, nil
	}
	const chunkSize = 512
	var blobIDs []string
	seenBlobIDs := map[string]struct{}{}
	for start := 0; start < len(gitPaths); start += chunkSize {
		end := min(start+chunkSize, len(gitPaths))
		args := []string{"ls-tree", "-r", "-z", "--full-tree", commitID, "--"}
		for _, p := range gitPaths[start:end] {
			args = append(args, ":(literal)"+p)
		}
		raw, err := OutputBytes(ctx, repoDir, args...)
		if err != nil {
			return nil, nil, err
		}
		blobIDs, err = ParseTreeRecords(raw, mountPath, snapshot, seenBlobIDs, blobIDs)
		if err != nil {
			return nil, nil, err
		}
	}
	return snapshot, blobIDs, nil
}

// FilesAtPaths reads file metadata and blob contents for gitPaths at commitID.
func FilesAtPaths(ctx context.Context, repoDir, commitID, mountPath string, gitPaths []string, known KnownBlobs) (Snapshot, error) {
	snapshot := Snapshot{}
	if len(gitPaths) == 0 {
		return snapshot, nil
	}
	const chunkSize = 512
	var totalBytes int64
	seenNewBlobs := map[string]struct{}{}
	for start := 0; start < len(gitPaths); start += chunkSize {
		end := min(start+chunkSize, len(gitPaths))
		args := []string{"ls-tree", "-r", "-z", "--full-tree", commitID, "--"}
		for _, p := range gitPaths[start:end] {
			args = append(args, ":(literal)"+p)
		}
		raw, err := OutputBytes(ctx, repoDir, args...)
		if err != nil {
			return nil, err
		}
		chunk, err := SnapshotFromTreeRecords(ctx, repoDir, raw, mountPath, known)
		if err != nil {
			return nil, err
		}
		for p, file := range chunk {
			if len(file.Data) > 0 {
				if _, seen := seenNewBlobs[file.GitBlobID]; !seen {
					seenNewBlobs[file.GitBlobID] = struct{}{}
					totalBytes += int64(len(file.Data))
					if totalBytes > MaxCommitBytes {
						return nil, status.Errorf(codes.ResourceExhausted, "imported commit blob bytes exceed %d byte limit", MaxCommitBytes)
					}
				}
			}
			snapshot[p] = file
		}
	}
	return snapshot, nil
}

// BlobContents reads all requested git blob IDs into memory.
func BlobContents(ctx context.Context, repoDir string, blobIDs []string) (map[string][]byte, error) {
	contents := make(map[string][]byte, len(blobIDs))
	if len(blobIDs) == 0 {
		return contents, nil
	}
	if err := StreamBlobContents(ctx, repoDir, blobIDs, nil, func(blobID string, data []byte) error {
		contents[blobID] = data
		return nil
	}); err != nil {
		return nil, err
	}
	return contents, nil
}

// StreamBlobContents streams each requested git blob via `git cat-file --batch`
// without holding the entire commit in memory. If beforeRead is non-nil, it is
// called with each blob's byte size before allocating its payload buffer so the
// caller can flush an earlier batch first.
func StreamBlobContents(
	ctx context.Context,
	repoDir string,
	blobIDs []string,
	beforeRead func(size int64) error,
	onBlob func(blobID string, data []byte) error,
) error {
	if len(blobIDs) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	cmd.Dir = repoDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	writeErrCh := make(chan error, 1)
	go func() {
		w := bufio.NewWriter(stdin)
		for _, blobID := range blobIDs {
			if _, err := fmt.Fprintln(w, blobID); err != nil {
				_ = stdin.Close()
				writeErrCh <- err
				return
			}
		}
		if err := w.Flush(); err != nil {
			_ = stdin.Close()
			writeErrCh <- err
			return
		}
		writeErrCh <- stdin.Close()
	}()
	abort := func() {
		_ = cmd.Process.Kill()
		<-writeErrCh
		_ = cmd.Wait()
	}
	reader := bufio.NewReader(stdout)
	var totalBytes int64
	for range blobIDs {
		header, err := reader.ReadString('\n')
		if err != nil {
			abort()
			return err
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			abort()
			return fmt.Errorf("malformed git cat-file header %q", strings.TrimSpace(header))
		}
		if fields[1] != "blob" {
			abort()
			return fmt.Errorf("git object %s is %s, want blob", fields[0], fields[1])
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			abort()
			return fmt.Errorf("invalid git blob size %q", fields[2])
		}
		if size > MaxBlobBytes {
			abort()
			return status.Errorf(codes.ResourceExhausted, "git blob %s is %d bytes, exceeds %d byte import limit", fields[0], size, MaxBlobBytes)
		}
		if totalBytes+size > MaxCommitBytes {
			abort()
			return status.Errorf(codes.ResourceExhausted, "imported commit blob bytes exceed %d byte limit", MaxCommitBytes)
		}
		if beforeRead != nil {
			if err := beforeRead(size); err != nil {
				abort()
				return err
			}
		}
		totalBytes += size
		data := make([]byte, size)
		if _, err := io.ReadFull(reader, data); err != nil {
			abort()
			return err
		}
		trailing, err := reader.ReadByte()
		if err != nil {
			abort()
			return err
		}
		if trailing != '\n' {
			abort()
			return fmt.Errorf("malformed git cat-file payload for %s", fields[0])
		}
		if err := onBlob(fields[0], data); err != nil {
			abort()
			return err
		}
	}
	if err := <-writeErrCh; err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git cat-file --batch: %s", msg)
	}
	return nil
}

// CommitMeta holds the parsed message and author metadata of a Git commit.
type CommitMeta struct {
	Subject     string
	Body        string
	FullMessage string
	AuthorName  string
	AuthorEmail string
	AuthoredAt  string // RFC 3339 in UTC
}

// ReadCommitMetadata reads an imported commit's subject (git's %s, the first
// paragraph joined into one line), body, full message and original author.
func ReadCommitMetadata(ctx context.Context, repoDir, commitID string) (CommitMeta, error) {
	out, err := Output(ctx, repoDir, "log", "-1", "--format=%an%x00%ae%x00%aI%x00%s%x00%B", commitID)
	if err != nil {
		return CommitMeta{}, err
	}
	parts := strings.SplitN(out, "\x00", 5)
	if len(parts) != 5 {
		return CommitMeta{}, fmt.Errorf("unexpected git log output for %s", ShortCommit(commitID))
	}
	meta := CommitMeta{
		AuthorName:  strings.TrimSpace(parts[0]),
		AuthorEmail: strings.TrimSpace(parts[1]),
		Subject:     strings.TrimSpace(parts[3]),
		FullMessage: strings.TrimRight(parts[4], " \t\r\n"),
	}
	if authored, err := time.Parse(time.RFC3339, strings.TrimSpace(parts[2])); err == nil {
		meta.AuthoredAt = authored.UTC().Format(time.RFC3339)
	}
	if _, body, ok := strings.Cut(meta.FullMessage, "\n"); ok {
		meta.Body = strings.TrimSpace(body)
	}
	if meta.Subject == "" {
		meta.Subject = "Import git commit " + ShortCommit(commitID)
	}
	return meta, nil
}

// ShortCommit returns up to the first 12 characters of a commit ID.
func ShortCommit(commitID string) string {
	if len(commitID) <= 12 {
		return commitID
	}
	return commitID[:12]
}

// Output runs git in dir and returns stdout as a string.
func Output(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := OutputBytes(ctx, dir, args...)
	return string(out), err
}

// OutputBytes runs git in dir and returns stdout bytes.
func OutputBytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return out, nil
}

// Run executes git with GIT_ALLOW_PROTOCOL pinned to allowProtocol.
func Run(ctx context.Context, dir, allowProtocol string, args ...string) error {
	return runGit(ctx, dir, allowProtocol, "", args...)
}

// runGit executes git with GIT_ALLOW_PROTOCOL pinned to allowProtocol, ambient
// Git credentials and global/system configs isolated, and an optional loopback
// HTTP proxy configured via GIT_CONFIG_* environment variables (so proxy
// credentials never appear in argv or error messages).
func runGit(ctx context.Context, dir, allowProtocol, proxyURL string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = sanitizedGitEnv(os.Environ(), allowProtocol, proxyURL)
	if dir != "" {
		cmd.Dir = dir
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return nil
}

// sanitizedGitEnv returns a subprocess environment for user-triggered git
// clone/fetch operations with ambient Git configs, credential helpers, askpass
// hooks, and SSH transports stripped so server-side imports can never reuse
// host/container credentials.
func sanitizedGitEnv(base []string, allowProtocol, proxyURL string) []string {
	env := make([]string, 0, len(base)+12)
	for _, kv := range base {
		switch {
		case strings.HasPrefix(kv, "GIT_ALLOW_PROTOCOL="),
			strings.HasPrefix(kv, "GIT_TERMINAL_PROMPT="),
			strings.HasPrefix(kv, "GIT_ASKPASS="),
			strings.HasPrefix(kv, "SSH_ASKPASS="),
			strings.HasPrefix(kv, "GIT_SSH="),
			strings.HasPrefix(kv, "GIT_SSH_COMMAND="),
			strings.HasPrefix(kv, "GIT_CONFIG_NOSYSTEM="),
			strings.HasPrefix(kv, "GIT_CONFIG_GLOBAL="),
			strings.HasPrefix(kv, "GIT_CONFIG_SYSTEM="),
			strings.HasPrefix(kv, "GIT_CONFIG_PARAMETERS="),
			strings.HasPrefix(kv, "GIT_CONFIG_COUNT="),
			strings.HasPrefix(kv, "GIT_CONFIG_KEY_"),
			strings.HasPrefix(kv, "GIT_CONFIG_VALUE_"),
			strings.HasPrefix(kv, "GIT_CREDENTIAL_"):
			continue
		case proxyURL != "" && (strings.HasPrefix(kv, "NO_PROXY=") ||
			strings.HasPrefix(kv, "no_proxy=") ||
			strings.HasPrefix(kv, "HTTP_PROXY=") ||
			strings.HasPrefix(kv, "http_proxy=") ||
			strings.HasPrefix(kv, "HTTPS_PROXY=") ||
			strings.HasPrefix(kv, "https_proxy=") ||
			strings.HasPrefix(kv, "ALL_PROXY=") ||
			strings.HasPrefix(kv, "all_proxy=")):
			continue
		default:
			env = append(env, kv)
		}
	}
	config := [][2]string{
		{"credential.helper", ""},
	}
	if proxyURL != "" {
		config = append(config, [2]string{"http.proxy", proxyURL})
	}
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ALLOW_PROTOCOL="+allowProtocol,
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)),
	)
	for i, kv := range config {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]),
		)
	}
	return env
}
