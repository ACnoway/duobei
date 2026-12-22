package api

import (
	"net/http"
	"os/exec"
	"path/filepath"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
)

// Report the current process configuration, not a stale enrollment capability
// snapshot or a list of every remote configured on the host.
func (s *Server) handleRepositoryLocations(w http.ResponseWriter, r *http.Request) {
	var enabled bool
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM nodes
		WHERE owner_id=? AND is_local=1 AND revoked_at IS NULL)`, getSession(r.Context()).UserID).Scan(&enabled); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "无法读取设备状态", "", "", true)
		return
	}
	local, cloud := []string{}, []string{}
	if enabled {
		for _, root := range s.agentCfg.AllowedRepos {
			if abs, err := filepath.Abs(root); err == nil && root != "" {
				local = append(local, abs)
			}
		}
		cloud = append(cloud, s.restic.RcloneRoots...)
	}
	_, err := exec.LookPath("rclone")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"localRoots": local, "rcloneRoots": cloud, "rcloneAvailable": enabled && err == nil})
}

func (s *Server) repositoryLocator(locator string) (string, error) {
	if engine.IsRclone(locator) {
		return locator, s.restic.CheckRemote(locator)
	}
	if !filepath.IsAbs(locator) {
		return "", agent.ErrPathNotAllowed
	}
	return agent.ValidateAllowedPath(locator, s.agentCfg.AllowedRepos)
}
