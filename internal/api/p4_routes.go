package api

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"path/filepath"
	"strconv"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/archive"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/maintenance"
	"github.com/ACnoway/duobei/internal/patrol"
	"github.com/ACnoway/duobei/internal/receiver"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func (s *Server) registerP4Routes() {
	// Disaster-recovery pause / resume
	s.mux.Handle("POST /api/v1/system/pause", s.requireAuth(true, http.HandlerFunc(s.handleSystemPause)))
	s.mux.Handle("POST /api/v1/system/resume", s.requireAuth(true, http.HandlerFunc(s.handleSystemResume)))

	// 4.01 Web restore: paginated file tree & streaming single-file download
	s.mux.Handle("GET /api/v1/replicas/{id}/entries", s.requireAuth(false, http.HandlerFunc(s.handleReplicaEntries)))
	s.mux.Handle("POST /api/v1/downloads", s.requireAuth(true, http.HandlerFunc(s.handleStreamDownload)))

	// 4.02 Offline archive restore budget estimate & reassembly
	s.mux.Handle("POST /api/v1/restores/archive-estimate", s.requireAuth(true, http.HandlerFunc(s.handleArchiveEstimate)))
	s.mux.Handle("POST /api/v1/restores/archive", s.requireAuth(true, http.HandlerFunc(s.handleArchiveRestore)))

	// 4.03 Scheduled panel self-backup
	s.mux.Handle("GET /api/v1/self-backups/schedule", s.requireAuth(false, http.HandlerFunc(s.handleGetSelfBackupSchedule)))
	s.mux.Handle("PUT /api/v1/self-backups/schedule", s.requireAuth(true, http.HandlerFunc(s.handlePutSelfBackupSchedule)))

	// 4.04 Managed receivers (credential rotation & mount sentinel protection)
	s.mux.Handle("GET /api/v1/receivers", s.requireAuth(false, http.HandlerFunc(s.handleListReceivers)))
	s.mux.Handle("POST /api/v1/receivers", s.requireAuth(true, http.HandlerFunc(s.handleCreateReceiver)))
	s.mux.Handle("POST /api/v1/receivers/{id}/rotate-credentials", s.requireAuth(true, http.HandlerFunc(s.handleRotateReceiverCreds)))
	s.mux.Handle("POST /api/v1/receivers/{id}/check-mount", s.requireAuth(true, http.HandlerFunc(s.handleCheckReceiverMount)))

	// 4.05 Patrols & Multi-channel Notifications (Webhook / Telegram / Email)
	s.mux.Handle("GET /api/v1/patrols", s.requireAuth(false, http.HandlerFunc(s.handleListPatrols)))
	s.mux.Handle("POST /api/v1/patrols", s.requireAuth(true, http.HandlerFunc(s.handleCreatePatrol)))
	s.mux.Handle("POST /api/v1/patrols/{id}/run", s.requireAuth(true, http.HandlerFunc(s.handleRunPatrol)))
	s.mux.Handle("GET /api/v1/notification-channels", s.requireAuth(false, http.HandlerFunc(s.handleListNotificationChannels)))
	s.mux.Handle("POST /api/v1/notification-channels", s.requireAuth(true, http.HandlerFunc(s.handleCreateNotificationChannel)))

	// 4.06 Opt-in per-repo Auto-Cleanup & Policies
	s.mux.Handle("PATCH /api/v1/repositories/{id}/auto-clean", s.requireAuth(true, http.HandlerFunc(s.handlePatchRepoAutoClean)))
	s.mux.Handle("GET /api/v1/cleanup-policies", s.requireAuth(false, http.HandlerFunc(s.handleListCleanupPolicies)))
	s.mux.Handle("POST /api/v1/cleanup-policies", s.requireAuth(true, http.HandlerFunc(s.handleCreateCleanupPolicy)))
	s.mux.Handle("POST /api/v1/cleanup-policies/{id}/run", s.requireAuth(true, http.HandlerFunc(s.handleRunCleanupPolicy)))
}

// SetPaused persists disaster-recovery pause mode in system_state.
func (s *Server) SetPaused(ctx context.Context, paused bool, reason string) error {
	p := 0
	if paused {
		p = 1
	}
	_, err := s.db.SQL.ExecContext(ctx, `
		INSERT INTO system_state(id, paused, pause_reason, updated_at) VALUES(1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET paused=excluded.paused, pause_reason=excluded.pause_reason, updated_at=excluded.updated_at
	`, p, reason, store.NowMillis())
	return err
}

// SystemPauseState returns whether scheduling/dispatches are currently paused.
func (s *Server) SystemPauseState(ctx context.Context) (bool, string) {
	var p int
	var reason string
	if err := s.db.SQL.QueryRowContext(ctx, `SELECT paused, pause_reason FROM system_state WHERE id=1`).Scan(&p, &reason); err != nil {
		return true, "pause_state_unavailable"
	}
	return p == 1, reason
}

func (s *Server) handleSystemPause(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Reason string `json:"reason"`
	}
	_ = decodeJSON(r, &req)
	if req.Reason == "" {
		req.Reason = "paused_by_operator"
	}
	if err := s.SetPaused(r.Context(), true, req.Reason); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "暂停状态保存失败", "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "system.pause", "system", "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"paused": true, "reason": req.Reason})
}

func (s *Server) handleSystemResume(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if err := s.SetPaused(r.Context(), false, ""); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "恢复状态保存失败", "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "system.resume", "system", "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"paused": false})
}

func (s *Server) handleReplicaEntries(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定", "", "", false)
		return
	}
	replicaID := r.PathValue("id")
	var (
		repoID, format, snapID, repoLocator, origin, ownerID string
		canWrite                                             int
		secretRef                                            sql.NullString
	)
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT rpl.repo_id, rpl.format, rpl.locator, rep.locator, rep.origin, rep.can_write, rep.secret_ref, e.owner_id
		FROM replicas rpl
		JOIN repositories rep ON rep.id = rpl.repo_id
		JOIN endpoints e ON e.id = rep.endpoint_id
		WHERE rpl.id=?
	`, replicaID).Scan(&repoID, &format, &snapID, &repoLocator, &origin, &canWrite, &secretRef, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "副本不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "replica.entries", replicaID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权浏览该副本文件树", "", "", false)
		return
	}
	if format != "restic" {
		writeErr(w, r, http.StatusUnprocessableEntity, "ARCHIVE_REQUIRES_REASSEMBLY", "这是离线归档包，无法直接浏览文件；请先检查空间并解包恢复", "", "", false)
		return
	}
	if !secretRef.Valid {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_CREDENTIAL", "缺少这个仓库的密码或密钥", "", "", false)
		return
	}
	passBytes, err := s.vault.DecryptCredential(r.Context(), secretRef.String)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "VAULT_ERROR", "密钥解密失败", "", "", false)
		return
	}

	listEntries := s.restic.ListSnapshotEntries
	switch r.URL.Query().Get("scope") {
	case "children":
		listEntries = s.restic.ListSnapshotChildren
	case "": // Preserve legacy recursive root listings.
	default:
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_SCOPE", "文件列表范围应为 children 或留空", "scope", "", false)
		return
	}
	subPath := r.URL.Query().Get("path")
	offset, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}

	cacheDir := filepath.Join(s.agentCfg.WorkDir, "cache", repoID)
	readOnly := origin == "imported" || canWrite == 0
	readID := s.beginRestoreRead(w, r, scheduler.RestoreRead{RepoID: repoID, ReplicaID: replicaID, Format: format, Locator: snapID})
	if readID == "" {
		return
	}
	page, err := listEntries(r.Context(), repoLocator, string(passBytes), cacheDir, snapID, subPath, offset, limit, readOnly)
	if !s.finishRestoreRead(w, r, readID, err == nil, 0) {
		return
	}
	if err != nil {
		if errors.Is(err, engine.ErrUnsafeSnapshotPath) {
			writeErr(w, r, http.StatusUnprocessableEntity, "UNSAFE_PATH", err.Error(), "path", "", false)
			return
		}
		writeErr(w, r, http.StatusUnprocessableEntity, "LIST_ENTRIES_FAILED", err.Error(), "", "", true)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleStreamDownload(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定", "", "", false)
		return
	}
	var req struct {
		ReplicaID string `json:"replicaId"`
		FilePath  string `json:"filePath"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	cleanPath, err := engine.ValidateSnapshotPath(req.FilePath)
	if err != nil || cleanPath == "/" {
		writeErr(w, r, http.StatusUnprocessableEntity, "UNSAFE_PATH", "文件路径不合法或超出允许范围", "filePath", "", false)
		return
	}

	var (
		repoID, format, snapID, repoLocator, origin, ownerID string
		canWrite                                             int
		secretRef                                            sql.NullString
	)
	err = s.db.SQL.QueryRowContext(r.Context(), `
		SELECT rpl.repo_id, rpl.format, rpl.locator, rep.locator, rep.origin, rep.can_write, rep.secret_ref, e.owner_id
		FROM replicas rpl
		JOIN repositories rep ON rep.id = rpl.repo_id
		JOIN endpoints e ON e.id = rep.endpoint_id
		WHERE rpl.id=?
	`, req.ReplicaID).Scan(&repoID, &format, &snapID, &repoLocator, &origin, &canWrite, &secretRef, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "副本不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "download.file", req.ReplicaID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权下载该副本文件", "", "", false)
		return
	}
	if format != "restic" || !secretRef.Valid {
		writeErr(w, r, http.StatusUnprocessableEntity, "UNSUPPORTED_FORMAT", "单文件下载目前只支持在线 Restic 快照", "", "", false)
		return
	}
	passBytes, err := s.vault.DecryptCredential(r.Context(), secretRef.String)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "VAULT_ERROR", "密钥解密失败", "", "", false)
		return
	}

	if err := s.restic.CheckRemote(repoLocator); err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "网盘目录已不在允许范围内", "", "", false)
		return
	}
	readID := s.beginRestoreRead(w, r, scheduler.RestoreRead{RepoID: repoID, ReplicaID: req.ReplicaID, Format: format, Locator: snapID})
	if readID == "" {
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "download.file", req.ReplicaID+":"+cleanPath, "allow", getReqID(r.Context()))
	filename := path.Base(cleanPath)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))

	cacheDir := filepath.Join(s.agentCfg.WorkDir, "cache", repoID)
	readOnly := origin == "imported" || canWrite == 0
	err = s.restic.StreamSnapshotFile(r.Context(), repoLocator, string(passBytes), cacheDir, snapID, cleanPath, readOnly, w)
	if finishErr := s.runner.FinishRestoreRead(readID, err == nil, 0); finishErr != nil || err != nil {
		// Response headers may already be written; audit failure cleanly
		_ = s.db.RecordAudit(r.Context(), sess.UserID, "download.file", req.ReplicaID+":"+cleanPath, "error", getReqID(r.Context()))
	}
}

func (s *Server) handleArchiveEstimate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ReplicaID          string `json:"replicaId"`
		AvailableTempBytes int64  `json:"availableTempBytes"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	var setDir, format, repoID string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT locator, format, repo_id FROM replicas WHERE id=?`, req.ReplicaID).Scan(&setDir, &format, &repoID); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "归档副本不存在", "", "", false)
		return
	}
	if format == "restic" {
		writeErr(w, r, http.StatusUnprocessableEntity, "NOT_ARCHIVE", "这是在线 Restic 快照，可以直接浏览或恢复，不需要解包", "", "", false)
		return
	}
	readID := s.beginRestoreRead(w, r, scheduler.RestoreRead{RepoID: repoID, ReplicaID: req.ReplicaID, Format: format, Locator: setDir})
	if readID == "" {
		return
	}
	est, err := archive.EstimateRestoreBudget(setDir, req.AvailableTempBytes)
	if !s.finishRestoreRead(w, r, readID, err == nil, 0) {
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "ESTIMATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, est)
}

func (s *Server) handleArchiveRestore(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		ReplicaID          string `json:"replicaId"`
		TargetDir          string `json:"targetDir"`
		AgePrivateKey      string `json:"agePrivateKey"`
		ResticRepoPassword string `json:"resticRepoPassword"`
		AvailableTempBytes int64  `json:"availableTempBytes"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}

	var batchID, repoID, format, setDir, ownerID string
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT rpl.batch_id, rpl.repo_id, rpl.format, rpl.locator, e.owner_id
		FROM replicas rpl
		JOIN repositories rep ON rep.id = rpl.repo_id
		JOIN endpoints e ON e.id = rep.endpoint_id
		WHERE rpl.id=?
	`, req.ReplicaID).Scan(&batchID, &repoID, &format, &setDir, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "归档副本不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "restore.archive", req.ReplicaID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权恢复该归档副本", "", "", false)
		return
	}

	canonTarget, err := agent.ValidateAllowedPath(req.TargetDir, s.agentCfg.AllowedRestores)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", err.Error(), "targetDir", "", false)
		return
	}
	if err := agent.CheckEmptyDir(canonTarget); err != nil {
		writeErr(w, r, http.StatusConflict, "TARGET_NOT_EMPTY", "目标目录不是空的，为避免覆盖已有文件已取消", "targetDir", "", false)
		return
	}

	rjID := s.beginRestoreRead(w, r, scheduler.RestoreRead{RepoID: repoID, ReplicaID: req.ReplicaID, Format: format, Locator: setDir, TargetDir: canonTarget})
	if rjID == "" {
		return
	}
	// Hold the guard across the first manifest read through final verification.
	est, err := archive.EstimateRestoreBudget(setDir, req.AvailableTempBytes)
	if err != nil {
		if s.finishRestoreRead(w, r, rjID, false, 0) {
			writeErr(w, r, http.StatusUnprocessableEntity, "ESTIMATE_FAILED", err.Error(), "", "", false)
		}
		return
	}
	if !est.Sufficient {
		if s.finishRestoreRead(w, r, rjID, false, est.DownloadBytes) {
			writeErr(w, r, http.StatusUnprocessableEntity, "INSUFFICIENT_TEMP_SPACE",
				fmt.Sprintf("临时空间不够：需要 %d 字节，当前可用 %d 字节", est.RequiredTempBytes, est.AvailableTempBytes), "", "", false)
		}
		return
	}

	// Load trusted Ed25519 signing public key from signing_keys
	var pubB64 string
	if err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT sk.public_key_b64
		FROM archive_sets a
		JOIN signing_keys sk ON sk.id = a.signer_id
		WHERE a.id=? AND a.batch_id=? AND a.repo_id=?
	`, est.SetID, batchID, repoID).Scan(&pubB64); err != nil {
		if s.finishRestoreRead(w, r, rjID, false, est.DownloadBytes) {
			writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_SIGNER", "找不到用来核验签名的公钥", "", "", false)
		}
		return
	}
	pubBytes, _ := base64.StdEncoding.DecodeString(pubB64)

	_, restErr := archive.VerifyAndRestoreArchive(r.Context(), s.restic, archive.RestoreSpec{
		SetDir:             setDir,
		TargetDir:          canonTarget,
		WorkDir:            s.agentCfg.WorkDir,
		TrustedPublicKey:   ed25519.PublicKey(pubBytes),
		AgePrivateKey:      req.AgePrivateKey,
		ResticRepoPassword: req.ResticRepoPassword,
	})
	if !s.finishRestoreRead(w, r, rjID, restErr == nil, est.DownloadBytes) {
		return
	}
	if restErr != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "ARCHIVE_RESTORE_FAILED", restErr.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "restore.archive", req.ReplicaID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"restoreJobId": rjID, "state": "succeeded", "targetDir": canonTarget, "estimate": est})
}

func (s *Server) handleGetSelfBackupSchedule(w http.ResponseWriter, r *http.Request) {
	var en, retain int
	var cronExpr, targetDir string
	var lastRun sql.NullInt64
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT enabled, cron_expr, retain_count, target_dir, last_run_at FROM self_backup_schedules WHERE id=1
	`).Scan(&en, &cronExpr, &retain, &targetDir, &lastRun)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "cronExpr": "0 4 * * *", "retainCount": 7, "targetDir": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": en == 1, "cronExpr": cronExpr, "retainCount": retain, "targetDir": targetDir, "lastRunAt": lastRun.Int64})
}

func (s *Server) handlePutSelfBackupSchedule(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Enabled     bool   `json:"enabled"`
		CronExpr    string `json:"cronExpr"`
		RetainCount int    `json:"retainCount"`
		TargetDir   string `json:"targetDir"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.CronExpr == "" {
		req.CronExpr = "0 4 * * *"
	}
	if req.RetainCount <= 0 {
		req.RetainCount = 7
	}
	en := 0
	if req.Enabled {
		en = 1
	}
	_, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO self_backup_schedules(id, enabled, cron_expr, retain_count, target_dir, updated_at)
		VALUES(1, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled, cron_expr=excluded.cron_expr, retain_count=excluded.retain_count, target_dir=excluded.target_dir, updated_at=excluded.updated_at
	`, en, req.CronExpr, req.RetainCount, req.TargetDir, store.NowMillis())
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "self_backup.schedule", "system", "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, req)
}

func (s *Server) handleListReceivers(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, owner_id, node_id, name, listen_addr, data_dir, sentinel_file, append_only, cred_version, state, last_mount_check_at, last_mount_ok, created_at
		FROM managed_receivers WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []receiver.ManagedReceiver{}
	for rows.Next() {
		var mr receiver.ManagedReceiver
		var nodeID sql.NullString
		var ao, mok int
		var lastCheck sql.NullInt64
		if rows.Scan(&mr.ID, &mr.OwnerID, &nodeID, &mr.Name, &mr.ListenAddr, &mr.DataDir, &mr.SentinelFile, &ao, &mr.CredVersion, &mr.State, &lastCheck, &mok, &mr.CreatedAt) == nil {
			if nodeID.Valid {
				v := nodeID.String
				mr.NodeID = &v
			}
			mr.AppendOnly = ao == 1
			mr.LastMountOK = mok == 1
			if lastCheck.Valid {
				v := lastCheck.Int64
				mr.LastMountCheckAt = &v
			}
			items = append(items, mr)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateReceiver(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name       string  `json:"name"`
		NodeID     *string `json:"nodeId"`
		ListenAddr string  `json:"listenAddr"`
		DataDir    string  `json:"dataDir"`
		AppendOnly *bool   `json:"appendOnly"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.NodeID != nil && !s.requireOwnedNode(w, r, *req.NodeID, true) {
		return
	}
	dir, err := s.localPath(r.Context(), req.DataDir, s.agentCfg.AllowedRepos)
	if err != nil || agent.CheckEmptyDir(dir) != nil {
		denyLocalPath(w, r, "dataDir")
		return
	}
	req.DataDir = dir
	ao := true
	if req.AppendOnly != nil {
		ao = *req.AppendOnly
	}
	rec, creds, err := receiver.Create(r.Context(), s.db, s.vault, sess.UserID, req.NodeID, req.Name, req.ListenAddr, req.DataDir, ao, getReqID(r.Context()))
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, vault.ErrVaultLocked) {
			status = http.StatusLocked
		}
		writeErr(w, r, status, "RECEIVER_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"receiver": rec, "initialCredentials": creds})
}

func (s *Server) validReceiverPath(r *http.Request) bool {
	id := r.PathValue("id")
	var dir, sentinel string
	err := s.db.SQL.QueryRowContext(r.Context(), `SELECT data_dir, sentinel_file FROM managed_receivers m WHERE id=? AND owner_id=?
		AND (node_id IS NULL OR EXISTS (SELECT 1 FROM nodes n WHERE n.id=m.node_id AND n.owner_id=m.owner_id AND n.is_local=1 AND n.revoked_at IS NULL))`, id, getSession(r.Context()).UserID).Scan(&dir, &sentinel)
	if err != nil || sentinel != filepath.Join(dir, ".duobei-mount-sentinel") {
		return false
	}
	protected, err := s.localExclusions(r.Context(), "", id)
	if err != nil {
		return false
	}
	canon, err := checkedPath(dir, s.agentCfg.AllowedRepos, protected)
	return err == nil && canon == dir
}

func (s *Server) handleRotateReceiverCreds(w http.ResponseWriter, r *http.Request) {
	if !s.validReceiverPath(r) {
		denyLocalPath(w, r, "dataDir")
		return
	}
	sess := getSession(r.Context())
	id := r.PathValue("id")
	creds, err := receiver.RotateCredentials(r.Context(), s.db, s.vault, id, sess.UserID, getReqID(r.Context()))
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, receiver.ErrMountLost) {
			status = http.StatusConflict
		} else if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeErr(w, r, status, "ROTATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, creds)
}

func (s *Server) handleCheckReceiverMount(w http.ResponseWriter, r *http.Request) {
	if !s.validReceiverPath(r) {
		denyLocalPath(w, r, "dataDir")
		return
	}
	id := r.PathValue("id")
	ok, err := receiver.CheckMountHealth(r.Context(), s.db, id)
	if err != nil {
		writeErr(w, r, http.StatusConflict, "MOUNT_LOST", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "mountOk": ok})
}

func (s *Server) handleListPatrols(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, repo_id, kind, interval_hours, max_evidence_age_hours, enabled, last_run_at, last_state
		FROM patrol_policies WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, repoID, kind, state string
		var iv, maxAge, en int
		var lastRun sql.NullInt64
		if rows.Scan(&id, &repoID, &kind, &iv, &maxAge, &en, &lastRun, &state) == nil {
			items = append(items, map[string]any{
				"id": id, "repoId": repoID, "kind": kind, "intervalHours": iv,
				"maxEvidenceAgeHours": maxAge, "enabled": en == 1, "lastRunAt": lastRun.Int64, "lastState": state,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreatePatrol(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		RepoID              string `json:"repoId"`
		Kind                string `json:"kind"` // structural, read_data
		IntervalHours       int    `json:"intervalHours"`
		MaxEvidenceAgeHours int    `json:"maxEvidenceAgeHours"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if _, ownerID, err := s.loadRepoWithOwner(r.Context(), req.RepoID); err != nil || ownerID != sess.UserID {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "repoId", "", false)
		return
	}
	if req.Kind == "" {
		req.Kind = "structural"
	}
	if req.IntervalHours <= 0 {
		req.IntervalHours = 24
	}
	if req.MaxEvidenceAgeHours <= 0 {
		req.MaxEvidenceAgeHours = 168
	}
	id := store.NewID("ptl")
	_, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO patrol_policies(id, owner_id, repo_id, kind, interval_hours, max_evidence_age_hours, enabled, created_at)
		VALUES(?,?,?,?,?,?,1,?)
	`, id, sess.UserID, req.RepoID, req.Kind, req.IntervalHours, req.MaxEvidenceAgeHours, store.NowMillis())
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "PATROL_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "repoId": req.RepoID, "kind": req.Kind})
}

func (s *Server) handleRunPatrol(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	res, err := patrol.RunPatrol(r.Context(), s.db, s.vault, s.restic, s.agentCfg.WorkDir, id, getSession(r.Context()).UserID)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "巡检策略或仓库不可用", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "PATROL_FAILED", err.Error(), "", "", true)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListNotificationChannels(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, name, channel, config_json, enabled, created_at FROM notification_channels WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, ch, cfg string
		var en int
		var at int64
		if rows.Scan(&id, &name, &ch, &cfg, &en, &at) == nil {
			items = append(items, map[string]any{"id": id, "name": name, "channel": ch, "config": patrol.PublicChannelConfig(ch, []byte(cfg)), "enabled": en == 1, "createdAt": at})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateNotificationChannel(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name    string          `json:"name"`
		Channel string          `json:"channel"` // webhook, telegram, email
		Config  json.RawMessage `json:"config"`
		Secret  string          `json:"secret"` // optional botToken or SMTP password
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	config, err := patrol.ChannelConfig(req.Channel, req.Config, req.Secret)
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_CHANNEL", "通知配置不对，密钥请通过 secret 字段单独提交", "config", "", false)
		return
	}
	var secretRef sql.NullString
	if req.Secret != "" {
		cred, err := s.vault.CreateCredential(r.Context(), sess.UserID, "notify:"+req.Name, "notification_secret", []byte(req.Secret))
		if err != nil {
			writeErr(w, r, http.StatusLocked, "VAULT_ERROR", err.Error(), "", "", false)
			return
		}
		secretRef = sql.NullString{String: cred.ID, Valid: true}
	}
	id := store.NewID("nch")
	raw, err := json.Marshal(config)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_CHANNEL", "通知配置无效", "config", "", false)
		return
	}
	_, err = s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO notification_channels(id, owner_id, name, channel, config_json, secret_ref, enabled, created_at)
		VALUES(?,?,?,?,?,?,1,?)
	`, id, sess.UserID, req.Name, req.Channel, string(raw), secretRef, store.NowMillis())
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "CHANNEL_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": req.Name, "channel": req.Channel})
}

func (s *Server) handlePatchRepoAutoClean(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	repoID := r.PathValue("id")
	repo, ownerID, err := s.loadRepoWithOwner(r.Context(), repoID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "repo.auto_clean", repo.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权修改该仓库自动清理开关", "", "", false)
		return
	}
	var req struct {
		AutoCleanEnabled bool `json:"autoCleanEnabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	val := 0
	if req.AutoCleanEnabled {
		val = 1
	}
	_, err = s.db.SQL.ExecContext(r.Context(), `UPDATE repositories SET auto_clean_enabled=? WHERE id=?`, val, repoID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.auto_clean", fmt.Sprintf("%s:enabled=%v", repoID, req.AutoCleanEnabled), "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"repoId": repoID, "autoCleanEnabled": req.AutoCleanEnabled})
}

func (s *Server) handleListCleanupPolicies(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, owner_id, repo_id, name, enabled, include_imported, require_verified_remote, max_evidence_age_hours, keep_latest_count, run_prune, last_run_at, last_result_json, created_at
		FROM cleanup_policies WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []maintenance.AutoCleanPolicy{}
	for rows.Next() {
		var p maintenance.AutoCleanPolicy
		var en, inc, rp int
		var lr sql.NullInt64
		var lres sql.NullString
		if rows.Scan(&p.ID, &p.OwnerID, &p.RepoID, &p.Name, &en, &inc, &p.RequireVerifiedRemote, &p.MaxEvidenceAgeHours, &p.KeepLatestCount, &rp, &lr, &lres, &p.CreatedAt) == nil {
			p.Enabled = en == 1
			p.IncludeImported = inc == 1
			p.RunPrune = rp == 1
			if lr.Valid {
				v := lr.Int64
				p.LastRunAt = &v
			}
			if lres.Valid {
				p.LastResult = json.RawMessage(lres.String)
			}
			items = append(items, p)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateCleanupPolicy(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		RepoID                string `json:"repoId"`
		Name                  string `json:"name"`
		Enabled               bool   `json:"enabled"`
		IncludeImported       bool   `json:"includeImported"`
		RequireVerifiedRemote int    `json:"requireVerifiedRemote"`
		MaxEvidenceAgeHours   int    `json:"maxEvidenceAgeHours"`
		KeepLatestCount       int    `json:"keepLatestCount"`
		RunPrune              bool   `json:"runPrune"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Name == "" {
		req.Name = "自动清理策略"
	}
	if _, ownerID, err := s.loadRepoWithOwner(r.Context(), req.RepoID); err != nil || ownerID != sess.UserID {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "repoId", "", false)
		return
	}
	if req.KeepLatestCount < 0 || req.RequireVerifiedRemote < 0 {
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_RETENTION", "保留份数和异地校验份数不能是负数", "", "", false)
		return
	}
	if req.MaxEvidenceAgeHours <= 0 {
		req.MaxEvidenceAgeHours = 168
	}
	id := store.NewID("clp")
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	_, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO cleanup_policies(id, owner_id, repo_id, name, enabled, include_imported, require_verified_remote, max_evidence_age_hours, keep_latest_count, run_prune, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)
	`, id, sess.UserID, req.RepoID, req.Name, b2i(req.Enabled), b2i(req.IncludeImported), req.RequireVerifiedRemote, req.MaxEvidenceAgeHours, req.KeepLatestCount, b2i(req.RunPrune), store.NowMillis())
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "POLICY_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "repoId": req.RepoID, "enabled": req.Enabled})
}

func (s *Server) handleRunCleanupPolicy(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	id := r.PathValue("id")
	paused, _ := s.SystemPauseState(r.Context())
	res, err := maintenance.RunAutoCleanup(r.Context(), s.db, s.vault, s.restic, s.agentCfg.WorkDir, id, paused, sess.UserID, getReqID(r.Context()), s.agentCfg.RepositoryRoots())
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "清理策略不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "AUTOCLEAN_FAILED", err.Error(), "", "", false)
		return
	}
	if res.Blocked {
		writeJSON(w, http.StatusConflict, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
