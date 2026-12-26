package agent

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// Only the server's embedded node consumes these host-managed grants. They
// are not part of the panel database, enrollment or the remote task protocol.
// In particular, a capture grant must not grant restore, sync or shell access.
func (cfg Config) CaptureRoots() []string {
	return cfg.localRoots("source", cfg.AllowedSources)
}

func (cfg Config) RepositoryRoots() []string {
	return cfg.localRoots("repo", cfg.AllowedRepos)
}

// Revalidate stored canonical locators before Restic reads as well as writes.
func (cfg Config) CheckLocalRepo(path string) error {
	canon, err := ValidateAllowedPath(path, cfg.RepositoryRoots())
	if err != nil || canon != path || CheckNoOverlap([]string{path}, cfg.LocalExclusions()) != nil {
		return ErrPathNotAllowed
	}
	return nil
}

func grantName(kind, path string) string {
	return fmt.Sprintf("%s-%x", kind, sha256.Sum256([]byte(path)))
}

func validGrant(path, state string) bool {
	if !filepath.IsAbs(path) || filepath.Dir(path) == path || len(path) > 4096 || !utf8.ValidString(path) ||
		strings.TrimSpace(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	// Never silently follow a substituted directory or grant an ancestor of
	// the state (which holds identity keys and the grants themselves).
	canonical, err := filepath.EvalSymlinks(path)
	return err == nil && canonical == path && CheckNoOverlap([]string{path}, []string{state}) == nil
}

func (cfg Config) localRoots(kind string, defaults []string) []string {
	if cfg.StateDir == "" {
		return defaults
	}
	dir := filepath.Join(cfg.StateDir, "local-grants")
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return defaults
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return defaults
	}
	roots := slices.Clone(defaults)
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), kind+"-") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		p := string(b)
		if err == nil && grantName(kind, p) == e.Name() && validGrant(p, cfg.StateDir) && !slices.Contains(roots, p) {
			roots = append(roots, p)
		}
	}
	return roots
}

// SetLocalGrant is for the local CLI only. Use a file per grant so concurrent
// edits cannot lose other grants. Removal must work with a disconnected disk.
func SetLocalGrant(state, kind, path string, revoke bool) error {
	if state == "" || (kind != "source" && kind != "repo") || !filepath.IsAbs(path) {
		return ErrPathNotAllowed
	}
	if info, err := os.Lstat(filepath.Join(state, "identity.json")); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("找不到本机身份，请先启用本机并检查 --agent-dir 和服务账号")
	}
	if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		return ErrPathNotAllowed
	}
	path = filepath.Clean(path)
	dir := filepath.Join(state, "local-grants")
	if info, err := os.Lstat(dir); err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
		return ErrPathNotAllowed
	}
	file := filepath.Join(dir, grantName(kind, path))
	if revoke {
		return os.Remove(file)
	}
	if !validGrant(path, state) {
		return fmt.Errorf("请指定已挂载的真实目录，不能使用卷根、符号链接或本机状态目录")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".grant-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(path)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), file)
}
