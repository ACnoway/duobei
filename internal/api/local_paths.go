package api

import (
	"context"
	"net/http"
	"path/filepath"

	"github.com/ACnoway/duobei/internal/agent"
)

// Protect storage even across owners. Only the chain/receiver currently being
// accessed may use its own directory; its source or restore target may not.
func (s *Server) protectedLocalPaths(ctx context.Context) ([]string, error) {
	return s.localExclusions(ctx, "", "")
}

func (s *Server) localExclusions(ctx context.Context, chainID, receiverID string) ([]string, error) {
	cfg := s.agentCfg
	paths := append([]string{cfg.StateDir, cfg.WorkDir, cfg.BinaryPath, s.db.Path}, cfg.ProtectedPaths...)
	rows, err := s.db.SQL.QueryContext(ctx, `
		SELECT locator FROM repositories
		UNION ALL SELECT data_dir FROM managed_receivers WHERE id<>?
		UNION ALL SELECT base_dir FROM archive_chains WHERE id<>?`, receiverID, chainID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if filepath.IsAbs(p) {
			paths = append(paths, p)
		}
	}
	return paths, rows.Err()
}

func (s *Server) localPath(ctx context.Context, path string, roots []string) (string, error) {
	protected, err := s.protectedLocalPaths(ctx)
	if err != nil {
		return "", err
	}
	return checkedPath(path, roots, protected)
}

func checkedPath(path string, roots, protected []string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", agent.ErrPathNotAllowed
	}
	canon, err := agent.ValidateAllowedPath(path, roots)
	if err != nil {
		return "", err
	}
	if err := agent.CheckNoOverlap([]string{canon}, protected); err != nil {
		return "", err
	}
	return canon, nil
}

func (s *Server) chainBase(ctx context.Context, base, id string) (string, error) {
	protected, err := s.localExclusions(ctx, id, "")
	if err != nil {
		return "", err
	}
	canon, err := checkedPath(base, s.agentCfg.AllowedRepos, protected)
	if err != nil {
		return "", err
	}
	if !filepath.IsLocal(id) || filepath.Base(id) != id || id == "." {
		return "", agent.ErrPathNotAllowed
	}
	dir := filepath.Join(canon, id)
	if resolved, err := agent.CanonicalPath(dir); err != nil || resolved != dir {
		return "", agent.ErrPathNotAllowed
	}
	return canon, nil
}

func denyLocalPath(w http.ResponseWriter, r *http.Request, field string) {
	writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "路径不在允许范围内、与受保护目录重叠或目标目录非空", field, "", false)
}
