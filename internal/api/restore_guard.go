package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
)

func (s *Server) beginRestoreRead(w http.ResponseWriter, r *http.Request, read scheduler.RestoreRead) string {
	read.OwnerID = getSession(r.Context()).UserID
	id, err := s.runner.BeginRestoreRead(r.Context(), read)
	switch {
	case err == nil:
		return id
	case errors.Is(err, scheduler.ErrRestoreBusy):
		writeErr(w, r, http.StatusConflict, "RESTORE_BUSY", "仓库正在维护或写入，请稍后重试", "", "", true)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库或副本不可用", "", "", false)
	default:
		writeErr(w, r, http.StatusInternalServerError, "RESTORE_GUARD_FAILED", "登记恢复保护失败，已停止读取", "", "", true)
	}
	return ""
}

func (s *Server) finishRestoreRead(w http.ResponseWriter, r *http.Request, id string, succeeded bool, estimatedBytes int64) bool {
	if err := s.runner.FinishRestoreRead(id, succeeded, estimatedBytes); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "RESTORE_FINALIZE_FAILED", "恢复状态写入失败，请核对任务和目标目录后再操作", "", "", false)
		return false
	}
	return true
}

// All chain members live in the same repo. Pin the requested member and the
// entire repository (including its predecessors) through replay and verification.
// A nil version selects the latest member for an impact scan.
func (s *Server) beginChainRead(w http.ResponseWriter, r *http.Request, chainID, target string, version *int) string {
	read := scheduler.RestoreRead{TargetDir: target}
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT p.id, p.repo_id, p.format, p.locator
		FROM archive_chains c JOIN chain_members m ON m.chain_id=c.id
		JOIN replicas p ON p.id=m.replica_id AND p.repo_id=c.repo_id
		WHERE c.id=? AND c.owner_id=? AND ((? IS NULL AND p.id=c.latest_replica_id) OR m.version_no=?)
	`, chainID, getSession(r.Context()).UserID, version, version).Scan(&read.ReplicaID, &read.RepoID, &read.Format, &read.Locator)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "未找到可读取的增量归档版本", "versionNo", "", false)
		return ""
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "查询增量归档版本失败", "", "", true)
		return ""
	}
	return s.beginRestoreRead(w, r, read)
}
