package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

// List only direct children of an operator-approved root. Decode individual
// JSON entries: a newline in a filename must not become a second directory.
func (r *ResticEngine) BrowseRcloneRoot(ctx context.Context, root string, visit func(string)) (free, total *uint64, err error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	env, err := r.cloudEnv(ctx, root, os.Environ())
	if err != nil {
		return nil, nil, err
	}
	bin := r.Rclone.Path()
	cmd := exec.CommandContext(ctx, bin, "lsjson", "--dirs-only", "--max-depth", "1", "--no-modtime", "--no-mimetype", "--", root)
	cmd.Env = env
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	if err := readRemoteFolders(pipe, visit); err != nil {
		cancel()
		_ = cmd.Wait()
		return nil, nil, err
	}
	if err := cmd.Wait(); err != nil {
		return nil, nil, err
	}

	// Some backends expose no quota. Never fall back to a recursive size scan.
	quotaCtx, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	about := exec.CommandContext(quotaCtx, bin, "about", "--json", "--", root)
	about.Env = env
	out, err := about.Output()
	var quota struct{ Free, Total *uint64 }
	if err != nil || json.Unmarshal(out, &quota) != nil {
		return nil, nil, nil
	}
	return quota.Free, quota.Total, nil
}

func readRemoteFolders(pipe io.Reader, visit func(string)) error {
	dec := json.NewDecoder(pipe)
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return errors.New("cannot list remote directories")
	}
	for dec.More() {
		var item struct {
			Path  string
			IsDir bool
		}
		if err := dec.Decode(&item); err != nil {
			return errors.New("invalid remote directory entry")
		}
		if item.IsDir && validRemotePart(item.Path) {
			visit(item.Path)
		}
	}
	if token, err := dec.Token(); err != nil || token != json.Delim(']') {
		return errors.New("incomplete remote directory listing")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing remote directory data")
	}
	return nil
}
