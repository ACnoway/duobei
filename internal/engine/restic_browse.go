package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"
)

var ErrUnsafeSnapshotPath = errors.New("unsafe snapshot path: path traversal rejected")

type SnapshotEntry struct {
	Name  string `json:"name"`
	Type  string `json:"type"` // file, dir, symlink
	Path  string `json:"path"`
	Size  int64  `json:"size,omitempty"`
	Mtime string `json:"mtime,omitempty"`
}

type EntriesPage struct {
	Items      []SnapshotEntry `json:"items"`
	Total      int             `json:"total"`
	NextCursor int             `json:"nextCursor"` // 0 when no more pages
}

// ValidateSnapshotPath rejects null bytes and any `..` traversal segment.
func ValidateSnapshotPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) || strings.Contains(raw, `\`) {
		return "", ErrUnsafeSnapshotPath
	}
	// Spaces can be part of a filename. Trimming may select a different file.
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", ErrUnsafeSnapshotPath
		}
	}
	cleaned := path.Clean("/" + raw)
	if strings.HasPrefix(cleaned, "/..") {
		return "", ErrUnsafeSnapshotPath
	}
	return cleaned, nil
}

// ListSnapshotEntries browses a fixed snapshot's file tree with pagination (read-only --no-lock supported).
func (r *ResticEngine) ListSnapshotEntries(ctx context.Context, repoPath, password, cacheDir, snapshotID, subPath string, offset, limit int, readOnly bool) (*EntriesPage, error) {
	return r.listSnapshot(ctx, repoPath, password, cacheDir, snapshotID, subPath, offset, limit, readOnly, false)
}

// ListSnapshotChildren pages over one directory, excluding the directory itself.
func (r *ResticEngine) ListSnapshotChildren(ctx context.Context, repoPath, password, cacheDir, snapshotID, subPath string, offset, limit int, readOnly bool) (*EntriesPage, error) {
	return r.listSnapshot(ctx, repoPath, password, cacheDir, snapshotID, subPath, offset, limit, readOnly, true)
}

func (r *ResticEngine) listSnapshot(ctx context.Context, repoPath, password, cacheDir, snapshotID, subPath string, offset, limit int, readOnly, childrenOnly bool) (*EntriesPage, error) {
	if err := ValidateSnapshotID(snapshotID); err != nil {
		return nil, err
	}
	cleanSub, err := ValidateSnapshotPath(subPath)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}

	args := make([]string, 0, 10)
	if readOnly {
		args = append(args, "--no-lock")
	}
	args = append(args, "--cache-dir", cacheDir, "ls", "--json", "--", snapshotID)
	// Without an explicit root filter Restic walks the entire snapshot.
	if childrenOnly || cleanSub != "/" {
		args = append(args, cleanSub)
	}

	stdout, stderr, code, runErr := r.runCaptured(ctx, repoPath, password, args, 60*time.Second)
	if runErr != nil || code != 0 {
		class, msg := classifyResticError(code, stderr, stdout, password)
		return nil, fmt.Errorf("[%s] %s", class, msg)
	}

	page := &EntriesPage{Items: make([]SnapshotEntry, 0, limit)}
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 8192), 512*1024)
	for scanner.Scan() {
		var entry SnapshotEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return nil, errors.New("无法解析快照文件列表")
		}
		if entry.Path == "" || (childrenOnly && (entry.Path == cleanSub || path.Dir(entry.Path) != cleanSub)) {
			continue
		}
		if page.Total >= offset && len(page.Items) < limit {
			page.Items = append(page.Items, entry)
		}
		page.Total++
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("快照文件列表读取不完整: %w", err)
	}
	if next := offset + len(page.Items); next < page.Total {
		page.NextCursor = next
	}
	return page, nil
}

// StreamSnapshotFile streams a single file directly from an exact Restic snapshot to w via `restic dump`.
func (r *ResticEngine) StreamSnapshotFile(ctx context.Context, repoPath, password, cacheDir, snapshotID, filePath string, readOnly bool, w io.Writer) error {
	if err := ValidateSnapshotID(snapshotID); err != nil {
		return err
	}
	cleanPath, err := ValidateSnapshotPath(filePath)
	if err != nil {
		return err
	}
	if cleanPath == "/" {
		return errors.New("cannot stream root directory as single file")
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return err
	}

	args := make([]string, 0, 10)
	if readOnly {
		args = append(args, "--no-lock")
	}
	args = append(args, "--cache-dir", cacheDir, "dump", "--", snapshotID, cleanPath)

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	if err := r.CheckRemote(repoPath); err != nil {
		return err
	}
	cmd := exec.CommandContext(runCtx, r.bin(), args...)
	setupProcessGroup(cmd)
	cmd.Env = resticEnv(repoPath, password, cacheDir)
	if err := r.configureCloud(runCtx, cmd, repoPath); err != nil {
		return err
	}
	cmd.Stdout = w
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			killProcessGroup(cmd)
		case <-done:
		}
	}()
	waitErr := cmd.Wait()
	close(done)
	if waitErr != nil {
		if IsRclone(repoPath) {
			return errors.New("网盘文件下载失败")
		}
		_, msg := classifyResticError(-1, stderr.Bytes(), nil, password)
		return errors.New(msg)
	}
	return nil
}
