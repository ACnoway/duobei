package api

import (
	"errors"
	"net/http"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/vault"
)

func (s *Server) cloudReady(w http.ResponseWriter, r *http.Request) bool {
	locations := s.repositoryLocations(w, r)
	if locations == nil {
		return false
	}
	if !locations.enabled {
		writeErr(w, r, 403, "NO_LOCAL_NODE", "请先启用本机", "", "", false)
		return false
	}
	if !s.vault.IsUnlocked() {
		writeErr(w, r, 423, "VAULT_LOCKED", "请先解锁密钥库", "", "", false)
		return false
	}
	return true
}

func (s *Server) handleInstallRclone(w http.ResponseWriter, r *http.Request) {
	if !s.cloudReady(w, r) {
		return
	}
	if err := s.restic.Rclone.Install(r.Context()); err != nil {
		writeErr(w, r, 422, "INSTALL_FAILED", err.Error()+"。请检查服务器网络、数据目录权限或由管理员安装后重试", "", "", true)
		return
	}
	_ = s.db.RecordAudit(r.Context(), getSession(r.Context()).UserID, "rclone.install", "local", "allow", getReqID(r.Context()))
	s.handleRepositoryLocations(w, r)
}

func (s *Server) handleSaveCloud(w http.ResponseWriter, r *http.Request) {
	if !s.cloudReady(w, r) {
		return
	}
	var req engine.CloudConfig
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if decodeJSON(r, &req) != nil {
		writeErr(w, r, 400, "INVALID_JSON", "请检查网盘连接信息", "", "", false)
		return
	}
	owner := getSession(r.Context()).UserID
	err := s.restic.SaveCloud(r.Context(), owner, req, r.Method == http.MethodPut)
	switch {
	case err == nil:
		_ = s.db.RecordAudit(r.Context(), owner, "rclone.connect", req.Root(), "allow", getReqID(r.Context()))
		s.handleRepositoryLocations(w, r)
	case errors.Is(err, engine.ErrCloudConflict):
		writeErr(w, r, 409, "CLOUD_EXISTS", err.Error(), "name", "", false)
	case errors.Is(err, engine.ErrCloudInvalid), errors.Is(err, engine.ErrCloudProbe):
		writeErr(w, r, 422, "CLOUD_INVALID", err.Error(), "", "", false)
	case errors.Is(err, vault.ErrVaultLocked):
		writeErr(w, r, 423, "VAULT_LOCKED", "请先解锁密钥库", "", "", false)
	default:
		writeErr(w, r, 500, "CLOUD_SAVE_FAILED", "网盘凭据保存失败，请重新查看已授权网盘", "", "", true)
	}
}
