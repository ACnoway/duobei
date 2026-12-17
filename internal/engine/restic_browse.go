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
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return "/", nil
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", ErrUnsafeSnapshotPath
		}
	}
	cleaned := path.Clean("/" + trimmed)
	if strings.HasPrefix(cleaned, "/..") {
		return "", ErrUnsafeSnapshotPath
	}
	return cleaned, nil
}

// ListSnapshotEntries browses a fixed snapshot's file tree with pagination (read-only --no-lock supported).
func (r *ResticEngine) ListSnapshotEntries(ctx context.Context, repoPath, password, cacheDir, snapshotID, subPath string, offset, limit int, readOnly bool) (*EntriesPage, error) {
	sid := strings.TrimSpace(snapshotID)
	if sid == "" || strings.EqualFold(sid, "latest") {
		return nil, errors.New("explicit snapshotId is required")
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
	args = append(args, "--cache-dir", cacheDir, "ls", "--json", sid)
	if cleanSub != "/" {
		args = append(args, cleanSub)
	}

	stdout, stderr, code, runErr := r.runCaptured(ctx, repoPath, password, args, 60*time.Second)
	if runErr != nil || code != 0 {
		class, msg := classifyResticError(code, stderr, stdout, password)
		return nil, fmt.Errorf("[%s] %s", class, msg)
	}

	var all []SnapshotEntry
	scanner := bufio.NewScanner(bytes.NewReader(stdout))
	scanner.Buffer(make([]byte, 8192), 512*1024)
	for scanner.Scan() {
		var raw struct {
			StructType string `json:"struct_type"`
			Name       string `json:"name"`
			Type       string `json:"type"`
			Path       string `json:"path"`
			Size       int64  `json:"size"`
			Mtime      string `json:"mtime"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &raw); err != nil {
			continue
		}
		if raw.StructType == "snapshot" || raw.Path == "" {
			continue
		}
		all = append(all, SnapshotEntry{
			Name:  raw.Name,
			Type:  raw.Type,
			Path:  raw.Path,
			Size:  raw.Size,
			Mtime: raw.Mtime,
		})
	}

	total := len(all)
	if offset >= total {
		return &EntriesPage{Items: []SnapshotEntry{}, Total: total, NextCursor: 0}, nil
	}
	end := offset + limit
	next := end
	if end >= total {
		end = total
		next = 0
	}
	return &EntriesPage{
		Items:      all[offset:end],
		Total:      total,
		NextCursor: next,
	}, nil
}

// StreamSnapshotFile streams a single file directly from an exact Restic snapshot to w via `restic dump`.
func (r *ResticEngine) StreamSnapshotFile(ctx context.Context, repoPath, password, cacheDir, snapshotID, filePath string, readOnly bool, w io.Writer) error {
	sid := strings.TrimSpace(snapshotID)
	if sid == "" || strings.EqualFold(sid, "latest") {
		return errors.New("explicit snapshotId is required")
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
	args = append(args, "--cache-dir", cacheDir, "dump", sid, cleanPath)

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(runCtx, r.bin(), args...)
	setupProcessGroup(cmd)
	cmd.Env = resticEnv(repoPath, password, cacheDir)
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
		_, msg := classifyResticError(-1, stderr.Bytes(), nil, password)
		return errors.New(msg)
	}
	return nil
}
