package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
)

type repositoryLocations struct {
	AgentDir          string   `json:"agentDir,omitempty"`
	LocalRoots        []string `json:"localRoots"`
	SourceRoots       []string `json:"sourceRoots"`
	RcloneRoots       []string `json:"rcloneRoots"`
	RcloneAvailable   bool     `json:"rcloneAvailable"`
	RcloneInstallable bool     `json:"rcloneInstallable"`
	ManagedRoots      []string `json:"managedRoots"`
	enabled           bool
}

// Both discovery and browsing use the current process configuration, never
// an enrollment snapshot or an arbitrary Rclone connection from the request.
func (s *Server) repositoryLocations(w http.ResponseWriter, r *http.Request) *repositoryLocations {
	w.Header().Set("Cache-Control", "no-store")
	var enabled bool
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM nodes
		WHERE owner_id=? AND is_local=1 AND revoked_at IS NULL)`, getSession(r.Context()).UserID).Scan(&enabled); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "无法读取设备状态", "", "", true)
		return nil
	}
	locations := &repositoryLocations{LocalRoots: []string{}, SourceRoots: []string{}, RcloneRoots: []string{}}
	if enabled {
		if s.agentCfg.StateDir != "" {
			locations.AgentDir, _ = filepath.Abs(s.agentCfg.StateDir)
		}
		for _, root := range s.agentCfg.RepositoryRoots() {
			if abs, err := filepath.Abs(root); err == nil && root != "" && !strings.ContainsAny(abs, "\r\n") {
				locations.LocalRoots = append(locations.LocalRoots, abs)
			}
		}
		for _, root := range s.agentCfg.CaptureRoots() {
			if abs, err := filepath.Abs(root); err == nil && root != "" && !strings.ContainsAny(abs, "\r\n") {
				locations.SourceRoots = append(locations.SourceRoots, abs)
			}
		}
		locations.RcloneRoots = append(locations.RcloneRoots, s.restic.RcloneRoots...)
		locations.enabled = true
		locations.ManagedRoots = s.restic.ManagedRoots(getSession(r.Context()).UserID)
		locations.RcloneRoots = append(locations.RcloneRoots, locations.ManagedRoots...)
		locations.RcloneAvailable = s.restic.Rclone.Path() != ""
		locations.RcloneInstallable = s.restic.Rclone.CanInstall()
	}
	return locations
}

func (s *Server) handleRepositoryLocations(w http.ResponseWriter, r *http.Request) {
	if locations := s.repositoryLocations(w, r); locations != nil {
		writeJSON(w, http.StatusOK, locations)
	}
}

func (s *Server) repositoryLocator(owner, locator string) (string, error) {
	if engine.IsRclone(locator) {
		if err := s.restic.CheckRemote(locator); err != nil {
			return "", err
		}
		root := strings.TrimPrefix(locator[:strings.LastIndexByte(locator, '/')], "rclone:")
		if !slices.Contains(s.restic.RcloneRoots, root) && !slices.Contains(s.restic.ManagedRoots(owner), root) {
			return "", agent.ErrPathNotAllowed
		}
		return locator, nil
	}
	if !filepath.IsAbs(locator) {
		return "", agent.ErrPathNotAllowed
	}
	return agent.ValidateAllowedPath(locator, s.agentCfg.RepositoryRoots())
}

// A broad disk grant must not permit creating a repository inside another
// repository or the panel's private data, even via a manually typed path.
func (s *Server) repositoryDestination(ctx context.Context, owner, locator string, importing bool) (string, error) {
	canon, err := s.repositoryLocator(owner, locator)
	if err != nil || engine.IsRclone(canon) {
		return canon, err
	}
	protected, err := s.protectedLocalPaths(ctx)
	if err != nil {
		return "", err
	}
	if importing {
		// An exact duplicate owned by this user goes through alias detection.
		var owned bool
		if err := s.db.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM repositories r JOIN endpoints e ON e.id=r.endpoint_id WHERE r.locator=? AND e.owner_id=?)`, canon, owner).Scan(&owned); err != nil {
			return "", err
		}
		if owned {
			protected = slices.DeleteFunc(protected, func(p string) bool { return p == canon })
		}
	}
	return canon, agent.CheckNoOverlap([]string{canon}, protected)
}

type folderList struct {
	Items      []string `json:"items"`
	SourcePath string   `json:"sourcePath,omitempty"`
	Truncated  bool     `json:"truncated"`
	FreeBytes  *uint64  `json:"freeBytes,omitempty"`
	TotalBytes *uint64  `json:"totalBytes,omitempty"`
}

func (s *Server) handleBrowseRepositoryLocation(w http.ResponseWriter, r *http.Request) {
	locations := s.repositoryLocations(w, r)
	if locations == nil {
		return
	}
	var req struct{ Kind, Root, Directory, Query string }
	if decodeJSON(r, &req) != nil || len(req.Directory) > 4096 || len(req.Query) > 256 {
		writeErr(w, r, http.StatusBadRequest, "INVALID_BROWSE_REQUEST", "请检查目录或搜索词", "", "", false)
		return
	}
	list := folderList{Items: []string{}}
	term := strings.ToLower(strings.TrimSpace(req.Query))
	visit := func(name string) {
		if list.Truncated || !strings.Contains(strings.ToLower(name), term) {
			return
		}
		if len(list.Items) == 200 {
			list.Truncated = true
			return
		}
		list.Items = append(list.Items, name)
	}
	ctx := r.Context()
	var err error
	switch {
	case req.Kind == "local" && slices.Contains(locations.LocalRoots, req.Root),
		req.Kind == "source" && slices.Contains(locations.SourceRoots, req.Root):
		var protected []string
		protected, err = s.protectedLocalPaths(ctx)
		if err == nil {
			list.FreeBytes, list.TotalBytes, err = browseLocal(ctx, req.Root, req.Directory, protected, visit)
			if err == nil && req.Kind == "source" {
				// Allow navigating through a parent of a protected location, but
				// never offer the entire parent for capture. Dispatch checks again.
				path := filepath.Join(req.Root, filepath.FromSlash(req.Directory))
				if _, check := checkedPath(path, locations.SourceRoots, protected); check == nil {
					list.SourcePath = path
				}
			}
		}
	case req.Kind == "rclone" && req.Directory == "" && slices.Contains(locations.RcloneRoots, req.Root):
		list.FreeBytes, list.TotalBytes, err = s.restic.BrowseRcloneRoot(ctx, req.Root, visit)
	default:
		err = agent.ErrPathNotAllowed
	}
	if errors.Is(err, agent.ErrPathNotAllowed) {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "该位置不可浏览，请重新选择已授权的目录", "directory", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "DIRECTORY_UNAVAILABLE", "无法列出目录，请检查挂载、连接或读取权限", "directory", "", true)
		return
	}
	slices.Sort(list.Items)
	writeJSON(w, http.StatusOK, list)
}

func browseableName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && name == strings.TrimSpace(name) &&
		utf8.ValidString(name) && !strings.ContainsAny(name, "/\\:\x00\n\r") && filepath.IsLocal(name)
}

func browseLocal(ctx context.Context, root, directory string, protected []string, visit func(string)) (*uint64, *uint64, error) {
	base, err := agent.CanonicalPath(root)
	if err != nil {
		return nil, nil, err
	}
	current := base
	var parts []string
	if directory != "" {
		parts = strings.Split(directory, "/")
		for _, name := range parts {
			if !browseableName(name) {
				return nil, nil, agent.ErrPathNotAllowed
			}
			current = filepath.Join(current, name)
		}
	}
	// Resolve exclusions once, not once per directory entry. The parent of
	// a protected folder may be browsed but the protected name is omitted.
	hidden := map[string]bool{}
	for _, p := range protected {
		if p == "" {
			continue
		}
		path, err := agent.CanonicalPath(p)
		if err != nil {
			return nil, nil, err
		}
		if agent.IsWithin(current, path) {
			return nil, nil, agent.ErrPathNotAllowed
		}
		if rel, err := filepath.Rel(current, path); err == nil && filepath.Base(rel) == rel {
			hidden[strings.ToLower(rel)] = true
		}
	}
	// Descend with directory handles, without following links between folders.
	dir, err := os.OpenRoot(base)
	if err != nil {
		return nil, nil, err
	}
	defer func() { dir.Close() }()
	for _, name := range parts {
		info, err := dir.Lstat(name)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, nil, agent.ErrPathNotAllowed
		}
		next, err := dir.OpenRoot(name)
		if err != nil {
			return nil, nil, err
		}
		opened, statErr := next.Stat(".")
		if statErr != nil || !os.SameFile(info, opened) {
			next.Close()
			return nil, nil, agent.ErrPathNotAllowed
		}
		dir.Close()
		dir = next
	}
	file, err := dir.Open(".")
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	for ctx.Err() == nil {
		entries, err := file.ReadDir(128)
		for _, item := range entries {
			name := item.Name()
			if item.IsDir() && item.Type()&os.ModeSymlink == 0 && browseableName(name) && !hidden[strings.ToLower(name)] {
				visit(name)
			}
		}
		if err == io.EOF {
			free, total := repositorySpace(file)
			return free, total, nil
		}
		if err != nil {
			return nil, nil, err
		}
	}
	return nil, nil, ctx.Err()
}
