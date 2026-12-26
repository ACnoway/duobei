package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ACnoway/duobei/internal/protocol"
)

func (cfg Config) restoreExclusions() []string {
	paths := append(cfg.LocalExclusions(), cfg.AllowedSources...)
	paths = append(paths, cfg.AllowedRepos...)
	if p := cfg.Capture; p != nil {
		paths = append(paths, p.Source, p.Repo)
	}
	return paths
}

// Remote grants must be dedicated directories, not just an arbitrary path
// beneath a broad source/storage grant. Re-evaluate on use, not just at hello.
func (cfg Config) restoreRoots() []string {
	roots := []string{}
	if !cfg.EnableRestore {
		return roots
	}
	protected := cfg.restoreExclusions()
	for _, raw := range cfg.AllowedRestores {
		path := filepath.Clean(raw)
		if !filepath.IsAbs(raw) || slices.Contains(strings.Split(filepath.ToSlash(raw), "/"), "..") ||
			slices.Contains(roots, path) || CheckNoOverlap([]string{path}, protected) != nil {
			continue
		}
		dir, err := openRestoreRoot(path)
		if err != nil {
			continue
		}
		if privateRestoreDir(dir, true) {
			roots = append(roots, path)
		}
		dir.Close()
	}
	return roots
}

func restoreName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && !strings.HasSuffix(name, ".") &&
		strings.TrimSpace(name) == name && utf8.ValidString(name) &&
		!strings.ContainsAny(name, "/\\:\x00\n\r") && filepath.IsLocal(name)
}

// Take one component at a time. Root alone follows links within the tree;
// Lstat + SameFile also reject those and swaps between inspection and open.
func restoreChild(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, ErrPathNotAllowed
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := dir.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		dir.Close()
		return nil, ErrPathNotAllowed
	}
	return dir, nil
}

func openRestoreRoot(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) == path ||
		strings.HasPrefix(filepath.ToSlash(path), "//") || len(path) > 4096 || !utf8.ValidString(path) ||
		strings.TrimSpace(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return nil, ErrPathNotAllowed
	}
	// Also pin the *ancestors* of the configured directory. os.OpenRoot(path)
	// directly would allow a link in its prefix to silently redirect the grant.
	volume := filepath.VolumeName(path) + string(filepath.Separator)
	dir, err := os.OpenRoot(volume)
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(path[len(volume):], string(filepath.Separator)) {
		next, err := restoreChild(dir, name)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}

// A missing configured root is never a creatable suffix. Validate the entire
// suffix before attempting even the first Mkdir.
func openRestoreDirectory(root, sub string, remote, create bool) (*os.Root, error) {
	var parts []string
	if sub != "" {
		parts = strings.Split(sub, "/")
		for _, name := range parts {
			if !restoreName(name) {
				return nil, ErrPathNotAllowed
			}
		}
	}
	dir, err := openRestoreRoot(root)
	if err != nil {
		return nil, ErrPathNotAllowed
	}
	if remote && !privateRestoreDir(dir, true) {
		dir.Close()
		return nil, ErrPathNotAllowed
	}
	for _, name := range parts {
		next, err := restoreChild(dir, name)
		if create && errors.Is(err, os.ErrNotExist) {
			if err = dir.Mkdir(name, 0700); err == nil {
				next, err = restoreChild(dir, name)
			}
		}
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
		if remote && !privateRestoreDir(dir, false) {
			dir.Close()
			return nil, ErrPathNotAllowed
		}
	}
	return dir, nil
}

// BrowseRestore lists one level under an exact configured root. The panel
// supplies its own protected paths and does not need the remote opt-in.
func BrowseRestore(cfg Config, protected []string, cmd protocol.RestoreCommand) protocol.RestoreReply {
	return browseRestore(context.Background(), cfg, protected, cmd, false)
}

func browseRestore(ctx context.Context, cfg Config, protected []string, cmd protocol.RestoreCommand, remote bool) protocol.RestoreReply {
	denied := protocol.RestoreReply{Code: "denied"}
	if len(cmd.Directory) > 4096 || len(cmd.Query) > 256 || !slices.Contains(cleanRoots(cfg.AllowedRestores), cmd.Root) {
		return denied
	}
	dir, err := openRestoreDirectory(cmd.Root, cmd.Directory, remote, false)
	if err != nil {
		return denied
	}
	defer dir.Close()
	current := filepath.Join(cmd.Root, filepath.FromSlash(cmd.Directory))
	if canonical, err := CanonicalPath(current); err != nil || canonical != current {
		return denied
	}
	hidden := make(map[string]bool)
	result := protocol.RestoreReply{Code: "ok", Items: []string{}, Empty: true}
	for _, p := range protected {
		if p == "" {
			continue
		}
		path, err := CanonicalPath(p)
		if err != nil || IsWithin(current, path) {
			return denied
		}
		if IsWithin(path, current) {
			result.Empty = false // even a planned, not-yet-created exclusion
			if rel, err := filepath.Rel(current, path); err == nil && filepath.Base(rel) == rel {
				hidden[strings.ToLower(rel)] = true
			}
		}
	}
	f, err := dir.Open(".")
	if err != nil {
		return protocol.RestoreReply{Code: "failed"}
	}
	defer f.Close()
	term := strings.ToLower(strings.TrimSpace(cmd.Query))
	for !result.Truncated {
		entries, err := f.ReadDir(128)
		for _, e := range entries {
			result.Empty = false // hidden entries, files and non-matches count too
			name := e.Name()
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 || !restoreName(name) || hidden[strings.ToLower(name)] ||
				!strings.Contains(strings.ToLower(name), term) {
				continue
			}
			if len(result.Items) == 200 {
				result.Truncated = true
				break
			}
			result.Items = append(result.Items, name)
		}
		if ctx.Err() != nil || (err != nil && err != io.EOF) {
			return protocol.RestoreReply{Code: "failed"}
		}
		if err == io.EOF {
			break
		}
	}
	slices.Sort(result.Items)
	return result
}

// With create=false a missing suffix is an acceptable destination but never
// created. With create=true return the very handle on which emptiness was
// checked, so the extractor never reopens an absolute target by name.
func restoreTarget(cfg Config, target string, create bool) (*os.Root, string) {
	if !filepath.IsAbs(target) || len(target) > 4096 || target != filepath.Clean(target) {
		return nil, "denied"
	}
	for _, root := range cfg.restoreRoots() {
		if !IsWithin(target, root) {
			continue
		}
		rel, err := filepath.Rel(root, target)
		if err != nil {
			return nil, "denied"
		}
		if rel == "." {
			rel = ""
		}
		dir, err := openRestoreDirectory(root, filepath.ToSlash(rel), true, create)
		if !create && errors.Is(err, os.ErrNotExist) {
			return nil, "ok"
		}
		if err != nil {
			return nil, "denied"
		}
		f, err := dir.Open(".")
		if err != nil {
			dir.Close()
			return nil, "failed"
		}
		names, err := f.Readdirnames(1)
		f.Close()
		if create && err == io.EOF {
			return dir, "ok"
		}
		dir.Close()
		if len(names) != 0 {
			return nil, "not_empty"
		}
		if err == io.EOF {
			return nil, "ok"
		}
		return nil, "failed"
	}
	return nil, "denied"
}
