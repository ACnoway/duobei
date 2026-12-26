package api

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/kit"
	"github.com/ACnoway/duobei/internal/maintenance"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func (s *Server) registerP3Routes() {
	s.mux.Handle("GET /api/v1/batches", s.requireAuth(false, http.HandlerFunc(s.handleListBatches)))
	s.mux.Handle("GET /api/v1/batches/{id}/replicas", s.requireAuth(false, http.HandlerFunc(s.handleGetBatchReplicas)))
	s.mux.Handle("GET /api/v1/flows/{id}/failed-copies", s.requireAuth(false, http.HandlerFunc(s.handleFailedCopies)))
	s.mux.Handle("POST /api/v1/replications", s.requireAuth(true, http.HandlerFunc(s.handleReplicateBatch)))

	s.mux.Handle("POST /api/v1/repositories/{id}/kits", s.requireAuth(true, http.HandlerFunc(s.handleExportKit)))
	s.mux.HandleFunc("GET /api/v1/kits/{id}/download", s.handleDownloadKit)

	s.mux.Handle("POST /api/v1/self-backups", s.requireAuth(true, http.HandlerFunc(s.handleCreateSelfBackup)))
	s.mux.Handle("GET /api/v1/self-backups", s.requireAuth(false, http.HandlerFunc(s.handleListSelfBackups)))

	s.mux.Handle("POST /api/v1/maintenance/previews", s.requireAuth(true, http.HandlerFunc(s.handleMaintenancePreview)))
	s.mux.Handle("POST /api/v1/maintenance/executions", s.requireAuth(true, http.HandlerFunc(s.handleMaintenanceExecute)))

	s.mux.Handle("GET /api/v1/overview/summary", s.requireAuth(false, http.HandlerFunc(s.handleOverviewSummary)))
}

func (s *Server) verifyReAuth(r *http.Request, adminPassword string) bool {
	sess := getSession(r.Context())
	if sess == nil || adminPassword == "" {
		return false
	}
	var hash string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT password_hash FROM users WHERE id=?`, sess.UserID).Scan(&hash); err != nil {
		return false
	}
	return auth.VerifyPassword(adminPassword, hash)
}

// Imported batches have no flow: derive their visibility from owned repositories.
const ownedBatches = `SELECT b.id, b.flow_id, b.captured_at, b.complete, b.provenance
	FROM batches b WHERE (b.flow_id IS NULL OR EXISTS (SELECT 1 FROM flows f WHERE f.id=b.flow_id AND f.owner_id=?))
	AND EXISTS (SELECT 1 FROM replicas p JOIN repositories r ON r.id=p.repo_id
		JOIN endpoints e ON e.id=r.endpoint_id WHERE p.batch_id=b.id AND e.owner_id=?)`

func (s *Server) handleListBatches(w http.ResponseWriter, r *http.Request) {
	actor := getSession(r.Context()).UserID
	rows, err := s.db.SQL.QueryContext(r.Context(), ownedBatches+` ORDER BY b.captured_at DESC, b.id DESC LIMIT 100`, actor, actor)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []store.Batch{}
	for rows.Next() {
		var b store.Batch
		var flw sql.NullString
		var comp int
		if rows.Scan(&b.ID, &flw, &b.CapturedAt, &comp, &b.Provenance) == nil {
			if flw.Valid {
				v := flw.String
				b.FlowID = &v
			}
			b.Complete = comp == 1
			items = append(items, b)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetBatchReplicas(w http.ResponseWriter, r *http.Request) {
	batchID := r.PathValue("id")
	var b store.Batch
	var flw sql.NullString
	var comp int
	actor := getSession(r.Context()).UserID
	err := s.db.SQL.QueryRowContext(r.Context(), ownedBatches+` AND b.id=?`, actor, actor, batchID).Scan(&b.ID, &flw, &b.CapturedAt, &comp, &b.Provenance)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "批次不存在", "", "", false)
		return
	}
	if flw.Valid {
		v := flw.String
		b.FlowID = &v
	}
	b.Complete = comp == 1

	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT r.id, r.repo_id, rep.name, r.format, r.locator, r.state, r.meta_json
		FROM replicas r
		JOIN repositories rep ON rep.id = r.repo_id
		JOIN endpoints e ON e.id=rep.endpoint_id
		WHERE r.batch_id = ? AND e.owner_id=?
	`, batchID, actor)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()

	type rRow struct {
		rid, repoID, repoName, format, loc, state, meta string
	}
	var rawRows []rRow
	for rows.Next() {
		var it rRow
		if rows.Scan(&it.rid, &it.repoID, &it.repoName, &it.format, &it.loc, &it.state, &it.meta) == nil {
			rawRows = append(rawRows, it)
		}
	}
	_ = rows.Close()

	replicas := []map[string]any{}
	for _, it := range rawRows {
		var latestCheckKind string
		var latestCheckAt sql.NullInt64
		var latestCheckPassed sql.NullInt64
		_ = s.db.SQL.QueryRowContext(r.Context(), `
			SELECT kind, passed, checked_at FROM checks WHERE replica_id=? ORDER BY checked_at DESC LIMIT 1
		`, it.rid).Scan(&latestCheckKind, &latestCheckPassed, &latestCheckAt)

		replicas = append(replicas, map[string]any{
			"id": it.rid, "repoId": it.repoID, "repoName": it.repoName, "format": it.format,
			"locator": it.loc, "state": it.state, "meta": json.RawMessage(it.meta),
			"verification": map[string]any{
				"kind":      latestCheckKind,
				"passed":    latestCheckPassed.Valid && latestCheckPassed.Int64 == 1,
				"checkedAt": latestCheckAt.Int64,
				"drilled":   latestCheckKind == "restore_drill",
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"batch": b, "replicas": replicas})
}

// Include failed pinned inputs even when the step is no longer in the active revision.
func (s *Server) handleFailedCopies(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, actor := r.PathValue("id"), getSession(ctx).UserID
	// A retry may remove a row while the operator pages through the queue.
	// Use the last sort key, not an offset or a reference to a still-failed row.
	type position struct {
		At                  int64
		Batch, Step, Target string
	}
	var after position
	raw := r.URL.Query().Get("cursor")
	if raw != "" {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || json.Unmarshal(data, &after) != nil || after.Batch == "" || after.Step == "" || after.Target == "" {
			writeErr(w, r, http.StatusBadRequest, "INVALID_CURSOR", "无效的分页游标", "cursor", "", false)
			return
		}
	}
	const pageSize = 20
	type failedCopy struct {
		FlowRev      int    `json:"flowRev"`
		StepID       string `json:"stepId"`
		BatchID      string `json:"batchId"`
		SourceRepoID string `json:"sourceRepoId"`
		TargetRepoID string `json:"targetRepoId"`
		CapturedAt   int64  `json:"capturedAt"`
		RetryCount   int    `json:"retryCount"`
		RetryAt      *int64 `json:"retryAt,omitempty"`
	}
	readError := func() {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "查询失败复制记录出错", "", "", false)
	}
	var owned bool
	if err := s.db.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM flows WHERE id=? AND owner_id=?)`, id, actor).Scan(&owned); err != nil {
		readError()
		return
	}
	if !owned {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "流程不存在", "", "", false)
		return
	}
	rows, err := s.db.SQL.QueryContext(ctx, `SELECT d.rev,d.step_id,d.batch_id,p.repo_id,d.target_id,b.captured_at,d.retry_count,
		CASE WHEN f.active_rev=d.rev THEN d.retry_at END
		FROM deliveries d JOIN flows f ON f.id=d.flow_id
		JOIN batches b ON b.id=d.batch_id AND b.flow_id=f.id
		JOIN replicas p ON p.id=d.source_replica_id AND p.batch_id=b.id
		WHERE d.flow_id=? AND f.owner_id=? AND d.state='failed' AND d.required=1 AND d.source_replica_id IS NOT NULL
		AND (?='' OR (b.captured_at,b.id,d.step_id,d.target_id)<(?,?,?,?))
		ORDER BY b.captured_at DESC,b.id DESC,d.step_id DESC,d.target_id DESC LIMIT ?`, id, actor, raw, after.At, after.Batch, after.Step, after.Target, pageSize+1)
	if err != nil {
		readError()
		return
	}
	defer rows.Close()
	items := make([]failedCopy, 0, pageSize+1)
	for rows.Next() {
		var c failedCopy
		if err := rows.Scan(&c.FlowRev, &c.StepID, &c.BatchID, &c.SourceRepoID, &c.TargetRepoID, &c.CapturedAt, &c.RetryCount, &c.RetryAt); err != nil {
			readError()
			return
		}
		items = append(items, c)
	}
	if rows.Err() != nil {
		readError()
		return
	}
	out := map[string]any{"items": items[:min(pageSize, len(items))]}
	if len(items) > pageSize {
		last := items[pageSize-1]
		data, _ := json.Marshal(position{last.CapturedAt, last.BatchID, last.StepID, last.TargetRepoID})
		out["nextCursor"] = base64.RawURLEncoding.EncodeToString(data)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleReplicateBatch(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req scheduler.ReplicationSpec
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.BatchID == "" || req.SourceRepoID == "" || req.TargetRepoID == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_FIELDS", "batchId、sourceRepoId、targetRepoId 均为必填", "", "", false)
		return
	}

	if req.RunnerNodeID != "" && !s.requireOwnedNode(w, r, req.RunnerNodeID, true) {
		return
	}
	res, err := s.runner.ReplicateBatch(r.Context(), sess.UserID, req)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "复制所需的批次、仓库或步骤不可用", "", "", false)
		return
	}
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, vault.ErrVaultLocked) {
			status = http.StatusLocked
		} else if errors.Is(err, store.ErrConflict) || errors.Is(err, scheduler.ErrNodeSlotExhausted) || errors.Is(err, scheduler.ErrWriterWaiting) {
			status = http.StatusConflict
		}
		message := err.Error()
		if req.RetryFailedOnly {
			message = "补传未确认成功，请核对批次状态、仓库授权和设备可用性"
		}
		writeErr(w, r, status, "REPLICATE_FAILED", message, "", "", true)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "batch.replicate", req.BatchID+"->"+req.TargetRepoID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleExportKit(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	repoID := r.PathValue("id")
	repo, ownerID, err := s.loadRepoWithOwner(r.Context(), repoID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "kit.export", repo.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权导出该仓库恢复包", "", "", false)
		return
	}
	var req struct {
		AdminPassword string `json:"adminPassword"`
		KitPassphrase string `json:"kitPassphrase"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if !s.authBudget.acquire(w, r) {
		return
	}
	defer s.authBudget.release()
	if !s.verifyReAuth(r, req.AdminPassword) {
		_ = s.db.RecordAudit(r.Context(), sess.UserID, "kit.export", repoID, "deny:reauth_failed", getReqID(r.Context()))
		writeErr(w, r, http.StatusForbidden, "REAUTH_REQUIRED", "导出恢复包前，请先输入管理员登录密码", "adminPassword", "", false)
		return
	}

	kitDir := filepath.Join(s.agentCfg.WorkDir, "kits")
	res, err := kit.ExportRepositoryKit(r.Context(), s.db, s.vault, repoID, sess.UserID, req.KitPassphrase, kitDir)
	if err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, vault.ErrVaultLocked) {
			status = http.StatusLocked
		}
		writeErr(w, r, status, "KIT_EXPORT_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "kit.export", repoID+":"+res.ID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleDownloadKit(w http.ResponseWriter, r *http.Request) {
	kitID := r.PathValue("id")
	token := r.URL.Query().Get("token")
	if token == "" {
		writeErr(w, r, http.StatusUnauthorized, "MISSING_TOKEN", "缺少单次下载令牌", "", "", false)
		return
	}

	var filePath string
	var expiresAt int64
	var downloadedAt sql.NullInt64
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT file_path, expires_at, downloaded_at FROM kit_exports WHERE id=? AND download_token_hash=?
	`, kitID, auth.HashToken(token)).Scan(&filePath, &expiresAt, &downloadedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusForbidden, "INVALID_TOKEN", "下载链接无效", "", "", false)
		return
	}
	if downloadedAt.Valid || store.NowMillis() > expiresAt {
		writeErr(w, r, http.StatusGone, "DOWNLOAD_EXPIRED_OR_USED", "下载链接已过期或用过了，请重新导出恢复包", "", "", false)
		return
	}

	// Atomically consume single-use download token
	res, err := s.db.SQL.ExecContext(r.Context(), `UPDATE kit_exports SET downloaded_at=? WHERE id=? AND downloaded_at IS NULL`, store.NowMillis(), kitID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, r, http.StatusGone, "DOWNLOAD_USED", "恢复包已被下载", "", "", false)
		return
	}

	raw, err := os.ReadFile(filePath)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "FILE_MISSING", "恢复包文件已过期清理", "", "", false)
		return
	}
	_ = os.Remove(filePath) // Delete ephemeral file right after single download

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+kitID+`.duobei-kit.enc"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleCreateSelfBackup(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	outDir := filepath.Join(s.agentCfg.WorkDir, "self-backups")
	res, err := kit.CreatePanelSelfBackup(r.Context(), s.db, s.vault.Status(), sess.UserID, outDir)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "SELF_BACKUP_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "system.self_backup", res.ID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleListSelfBackups(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, file_path, sha256, bytes, schema_version, vault_key_version, created_at
		FROM self_backups WHERE actor=? ORDER BY created_at DESC LIMIT 30
	`, getSession(r.Context()).UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []kit.SelfBackupResult{}
	for rows.Next() {
		var sb kit.SelfBackupResult
		if rows.Scan(&sb.ID, &sb.FilePath, &sb.SHA256, &sb.Bytes, &sb.SchemaVersion, &sb.VaultKeyVersion, &sb.CreatedAt) == nil {
			items = append(items, sb)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleMaintenancePreview(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req maintenance.PreviewRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	repo, ownerID, err := s.loadRepoWithOwner(r.Context(), req.RepoID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "maintenance.preview", repo.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权预览该仓库维护计划", "", "", false)
		return
	}
	res, err := maintenance.PreviewPlan(r.Context(), s.db, sess.UserID, req)
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "PREVIEW_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "maintenance.preview", res.PlanID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleMaintenanceExecute(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		PlanID        string `json:"planId"`
		Digest        string `json:"digest"`
		AdminPassword string `json:"adminPassword"`
		RunPrune      bool   `json:"runPrune"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if !s.authBudget.acquire(w, r) {
		return
	}
	verified := s.verifyReAuth(r, req.AdminPassword)
	s.authBudget.release()
	if !verified {
		_ = s.db.RecordAudit(r.Context(), sess.UserID, "maintenance.execute", req.PlanID, "deny:reauth_failed", getReqID(r.Context()))
		writeErr(w, r, http.StatusForbidden, "REAUTH_REQUIRED", "清理快照前，请先输入管理员登录密码", "adminPassword", "", false)
		return
	}

	res, err := maintenance.ExecutePlan(r.Context(), s.db, s.vault, s.restic, s.agentCfg.WorkDir, req.PlanID, req.Digest, sess.UserID, req.RunPrune, s.agentCfg.RepositoryRoots())
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "维护计划不存在", "", "", false)
		case errors.Is(err, store.ErrConflict):
			writeErr(w, r, http.StatusConflict, "REPO_BUSY", "仓库正在使用，请稍后重试", "", "", true)
		case errors.Is(err, vault.ErrVaultLocked):
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定", "", "", false)
		case errors.Is(err, maintenance.ErrMaintainForbidden):
			_ = s.db.RecordAudit(r.Context(), sess.UserID, "maintenance.execute", req.PlanID, "deny:can_maintain_false", getReqID(r.Context()))
			writeErr(w, r, http.StatusForbidden, "MAINTAIN_DISABLED", err.Error(), "", "", false)
		case errors.Is(err, maintenance.ErrPlanStale), errors.Is(err, maintenance.ErrPlanExpired), errors.Is(err, maintenance.ErrDigestMismatch):
			writeErr(w, r, http.StatusConflict, "PLAN_STALE", err.Error(), "", "", false)
		default:
			writeErr(w, r, http.StatusUnprocessableEntity, "MAINTAIN_FAILED", err.Error(), "", "", false)
		}
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "maintenance.execute", req.PlanID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, res)
}

// handleOverviewSummary reports per-destination latest restorable source batch timestamp (ordered by source captured_at,
// NEVER inflated by late arrival of older batches!), RPO gap, unverified count, and replica gaps.
func (s *Server) handleOverviewSummary(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	now := store.NowMillis()

	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT rep.id, rep.name, rep.origin, rep.can_write, rep.can_maintain
		FROM repositories rep
		JOIN endpoints e ON e.id = rep.endpoint_id
		WHERE e.owner_id=? AND rep.detached_at IS NULL
		ORDER BY rep.created_at ASC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()

	type repoRow struct {
		id, name, origin string
		cw, cm           int
	}
	var repoRows []repoRow
	for rows.Next() {
		var rr repoRow
		if rows.Scan(&rr.id, &rr.name, &rr.origin, &rr.cw, &rr.cm) == nil {
			repoRows = append(repoRows, rr)
		}
	}
	_ = rows.Close()

	destinations := []map[string]any{}
	for _, rr := range repoRows {
		var latestSourceCapturedAt sql.NullInt64
		var verifiedCount, unverifiedCount int
		_ = s.db.SQL.QueryRowContext(r.Context(), `
			SELECT MAX(b.captured_at), COUNT(*)
			FROM replicas r
			JOIN batches b ON b.id = r.batch_id
			WHERE r.repo_id=? AND b.complete=1 AND r.state IN ('verified','verified_upload','imported_readonly')
		`, rr.id).Scan(&latestSourceCapturedAt, &verifiedCount)

		_ = s.db.SQL.QueryRowContext(r.Context(), `
			SELECT COUNT(*) FROM replicas WHERE repo_id=? AND state='unverified'
		`, rr.id).Scan(&unverifiedCount)

		var rpoGapSeconds int64 = -1
		if latestSourceCapturedAt.Valid {
			rpoGapSeconds = (now - latestSourceCapturedAt.Int64) / 1000
			if rpoGapSeconds < 0 {
				rpoGapSeconds = 0
			}
		}

		destinations = append(destinations, map[string]any{
			"repoId":                     rr.id,
			"name":                       rr.name,
			"origin":                     rr.origin,
			"canWrite":                   rr.cw == 1,
			"canMaintain":                rr.cm == 1,
			"verifiedReplicas":           verifiedCount,
			"unverifiedReplicas":         unverifiedCount,
			"latestRestorableCapturedAt": latestSourceCapturedAt.Int64,
			"rpoGapSeconds":              rpoGapSeconds,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"asOf":         now,
		"destinations": destinations,
	})
}
