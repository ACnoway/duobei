package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

type repoRequest struct {
	Name       string `json:"name"`
	EndpointID string `json:"endpointId"`
	Locator    string `json:"locator"`
	Password   string `json:"password"`
	SecretRef  string `json:"secretRef"`
}

// handleImportRepository imports an existing Restic repository in strict read-only mode (zero writes).
func (s *Server) handleImportRepository(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定，无法导入仓库", "", "", false)
		return
	}

	var req repoRequest
	rawBody, err := readBodyAndDecode(r, &req)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	status, ref, handled, err := s.checkIdempotency(r.Context(), sess.UserID, "POST /api/v1/repositories/imports", idemKey, rawBody)
	if err != nil && !handled {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "无法核对导入请求", "", "", true)
		return
	}
	if handled {
		if err != nil {
			writeErr(w, r, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "相同幂等键提交了不同内容", "", "", false)
			return
		}
		var prior struct {
			ID    string `json:"id"`
			Count int    `json:"count"`
		}
		if json.Unmarshal([]byte(ref), &prior) != nil {
			// Older imports stored only the repository ID.
			prior.ID = ref
			if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT count(*) FROM replicas WHERE repo_id=? AND format='restic'`, ref).Scan(&prior.Count); err != nil {
				writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "无法读取快照索引", "", "", true)
				return
			}
		}
		repo, owner, err := s.loadRepoWithOwner(r.Context(), prior.ID)
		if err != nil || owner != sess.UserID {
			writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
			return
		}
		writeJSON(w, status, map[string]any{"repository": repo, "importedSnapshots": prior.Count})
		return
	}
	bodyHash := ref

	req.Locator = strings.TrimSpace(req.Locator)
	if req.Locator == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_LOCATOR", "仓库路径不能为空", "locator", "", false)
		return
	}
	canonPath, err := s.repositoryDestination(r.Context(), sess.UserID, req.Locator, true)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "此位置未授权或与受保护目录重叠，请选择其他目录", "locator", "", false)
		return
	}
	epID, secretRef, password, ok := s.resolveRepoAccess(w, r, req)
	if !ok {
		return
	}
	if password == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_PASSWORD", "导入仓库需要填写密码或选择已保存的密钥", "password", "", false)
		return
	}

	// Strictly read-only probe: NEVER calls restic init, unlock, or repair!
	tempCache := filepath.Join(s.agentCfg.WorkDir, "cache", "probe")
	cfg, err := s.restic.ProbeReadOnly(r.Context(), canonPath, password, tempCache)
	if err != nil {
		_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.import", canonPath, "deny:probe_failed", getReqID(r.Context()))
		writeErr(w, r, http.StatusUnprocessableEntity, "REPO_PROBE_FAILED", err.Error(), "locator", "", false)
		return
	}

	physKey, err := engine.PhysicalKey(epID, canonPath)
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_PATH", err.Error(), "locator", "", false)
		return
	}

	// Check for duplicate physical_key (alias detection, never double-count same physical repo).
	var existingID, existingOwner string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT p.id,e.owner_id FROM repositories p JOIN endpoints e ON e.id=p.endpoint_id WHERE p.physical_key=?`, physKey).Scan(&existingID, &existingOwner); err == nil {
		if existingOwner != sess.UserID {
			writeErr(w, r, http.StatusConflict, "REPO_ALREADY_EXISTS", "这个仓库已经添加过了", "locator", "", false)
			return
		}
		_, _ = s.db.SQL.ExecContext(r.Context(), `
			INSERT OR IGNORE INTO repository_aliases(endpoint_id, locator, repo_id, created_at) VALUES(?,?,?,?)
		`, epID, req.Locator, existingID, store.NowMillis())
		writeErr(w, r, http.StatusConflict, "REPO_ALREADY_EXISTS", "这是同一个仓库（已记为别名，不会重复统计）："+existingID, "locator", "", false)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "无法核对仓库登记信息", "", "", true)
		return
	}

	repoID := store.NewID("rep")
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = filepath.Base(canonPath)
	}
	snaps, err := s.restic.ListSnapshots(r.Context(), canonPath, password, tempCache, true)
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "SNAPSHOT_LIST_FAILED", "列举快照失败，未导入仓库", "", "", true)
		return
	}
	err = s.vault.WithEnvelopeTx(r.Context(), func(tx *vault.EnvelopeTx) error {
		if err := checkRepoAccess(r.Context(), tx.Tx, sess.UserID, epID, secretRef); err != nil {
			return err
		}
		if secretRef == "" {
			cred, err := tx.CreateCredential(r.Context(), sess.UserID, "repo:"+name, "restic_password", []byte(password))
			if err != nil {
				return err
			}
			secretRef = cred.ID
		}
		if err := snapshotWrite(tx.ExecContext(r.Context(), `
			INSERT INTO repositories(id, endpoint_id, name, locator, physical_key, native_id, origin, secret_ref, can_write, can_maintain, grant_rev, created_at)
			VALUES(?,?,?,?,?,?,'imported',?,0,0,1,?)
		`, repoID, epID, name, canonPath, physKey, cfg.ID, secretRef, store.NowMillis())); err != nil {
			return err
		}
		if err := indexSnapshots(r.Context(), tx.Tx, repoID, snaps); err != nil {
			return err
		}
		if idemKey != "" {
			result := fmt.Sprintf(`{"id":%q,"count":%d}`, repoID, len(snaps))
			return snapshotWrite(tx.ExecContext(r.Context(), `INSERT INTO request_keys(actor,route,key,body_hash,status_code,result_ref,created_at)
				VALUES(?,?,?,?,?,?,?)`, sess.UserID, "POST /api/v1/repositories/imports", idemKey, bodyHash, http.StatusCreated, result, store.NowMillis()))
		}
		return nil
	})
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "IMPORT_FAILED", "仓库与快照索引登记失败，未完成导入", "", "", true)
		return
	}

	_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.import", repoID, "allow", getReqID(r.Context()))

	repo, err := s.loadRepo(r.Context(), repoID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "仓库已导入，读取登记信息失败", "", "", true)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"repository":        repo,
		"importedSnapshots": len(snaps),
	})
}

// handleCreateRepository initializes a new managed Restic repository in an empty directory.
func (s *Server) handleCreateRepository(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定，无法新建仓库", "", "", false)
		return
	}

	var req repoRequest
	rawBody, err := readBodyAndDecode(r, &req)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	idemKey := r.Header.Get("Idempotency-Key")
	if status, ref, handled, err := s.checkIdempotency(r.Context(), sess.UserID, "POST /api/v1/repositories", idemKey, rawBody); handled {
		if err != nil {
			writeErr(w, r, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "相同幂等键提交了不同内容", "", "", false)
			return
		}
		repo, _ := s.loadRepo(r.Context(), ref)
		writeJSON(w, status, repo)
		return
	}
	bodyHash := ""
	if idemKey != "" {
		_, bodyHash, _, _ = s.checkIdempotency(r.Context(), sess.UserID, "POST /api/v1/repositories", idemKey, rawBody)
	}

	req.Locator = strings.TrimSpace(req.Locator)
	if req.Locator == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_LOCATOR", "仓库路径不能为空", "locator", "", false)
		return
	}
	canonPath, err := s.repositoryDestination(r.Context(), sess.UserID, req.Locator, false)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "此位置未授权或与受保护目录重叠，请选择其他目录", "locator", "", false)
		return
	}
	if !engine.IsRclone(canonPath) && agent.CheckEmptyDir(canonPath) != nil {
		writeErr(w, r, http.StatusConflict, "TARGET_NOT_EMPTY", "新建仓库请选空目录；想接入已有仓库请点「导入已有仓库」", "locator", "", false)
		return
	}

	epID, secretRef, password, ok := s.resolveRepoAccess(w, r, req)
	if !ok {
		return
	}
	if len(password) < 8 {
		writeErr(w, r, http.StatusUnprocessableEntity, "WEAK_PASSWORD", "仓库密码至少需要 8 位", "password", "", false)
		return
	}

	repoID := store.NewID("rep")
	cacheDir := filepath.Join(s.agentCfg.WorkDir, "cache", repoID)
	cfg, err := s.restic.InitManaged(r.Context(), canonPath, password, cacheDir)
	if errors.Is(err, agent.ErrTargetNotEmpty) {
		writeErr(w, r, http.StatusConflict, "TARGET_NOT_EMPTY", "新建仓库请选空目录；接入已有仓库请改用只读导入", "locator", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "REPO_INIT_FAILED", err.Error(), "locator", "", false)
		return
	}

	if secretRef == "" {
		credName := req.Name
		if credName == "" {
			credName = filepath.Base(canonPath)
		}
		cred, err := s.vault.CreateCredential(r.Context(), sess.UserID, "repo:"+credName, "restic_password", []byte(password))
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, "VAULT_ERROR", err.Error(), "", "", false)
			return
		}
		secretRef = cred.ID
	}

	physKey, _ := engine.PhysicalKey(epID, canonPath)
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = filepath.Base(canonPath)
	}
	_, err = s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO repositories(id, endpoint_id, name, locator, physical_key, native_id, origin, secret_ref, can_write, can_maintain, grant_rev, created_at)
		VALUES(?,?,?,?,?,?,'managed',?,1,0,1,?)
	`, repoID, epID, name, canonPath, physKey, cfg.ID, secretRef, store.NowMillis())
	if err != nil {
		writeErr(w, r, http.StatusConflict, "REPO_INSERT_FAILED", err.Error(), "", "", false)
		return
	}

	_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.create", repoID, "allow", getReqID(r.Context()))
	s.saveIdempotency(r.Context(), sess.UserID, "POST /api/v1/repositories", idemKey, bodyHash, http.StatusCreated, repoID)

	repo, _ := s.loadRepo(r.Context(), repoID)
	writeJSON(w, http.StatusCreated, repo)
}

func (s *Server) handleListRepositories(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	includeDetached := r.URL.Query().Get("includeDetached") == "true"
	query := `
		SELECT r.id, r.endpoint_id, r.name, r.locator, r.physical_key, r.native_id, r.origin,
		       r.read_ref, r.write_ref, r.maintenance_ref, r.secret_ref,
		       r.can_write, r.can_maintain, r.grant_rev, r.detached_at, r.created_at
		FROM repositories r
		JOIN endpoints e ON e.id = r.endpoint_id
		WHERE e.owner_id = ?
	`
	if !includeDetached {
		query += ` AND r.detached_at IS NULL`
	}
	query += ` ORDER BY r.created_at DESC`

	rows, err := s.db.SQL.QueryContext(r.Context(), query, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	// Report only the current process allowlist, not network or credential health.
	type repoItem struct {
		*store.Repository
		RcloneRootAllowed *bool `json:"rcloneRootAllowed,omitempty"`
	}
	items := []repoItem{}
	for rows.Next() {
		if repo, err := scanRepo(rows); err == nil {
			item := repoItem{Repository: repo}
			if engine.IsRclone(repo.Locator) {
				allowed := s.restic.CheckRemote(repo.Locator) == nil
				item.RcloneRootAllowed = &allowed
			}
			items = append(items, item)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetRepository(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	repo, ownerID, err := s.loadRepoWithOwner(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "repo.read", repo.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权访问该仓库", "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, repo)
}

func (s *Server) handleListRepoSnapshots(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	repoID := r.PathValue("id")
	repo, ownerID, err := s.loadRepoWithOwner(r.Context(), repoID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "repo.snapshots", repo.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权查看该仓库快照", "", "", false)
		return
	}

	if r.Method == http.MethodPost {
		if !s.refreshRepoSnapshots(w, r, repo) {
			return
		}
	} else if r.URL.Query().Get("refresh") == "true" {
		w.Header().Set("Allow", "GET, HEAD")
		writeErr(w, r, http.StatusMethodNotAllowed, "REFRESH_REQUIRES_POST", "请改用 POST /api/v1/repositories/{id}/snapshots/refresh", "", "", false)
		return
	}

	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT r.id, r.batch_id, r.repo_id, r.format, r.locator, r.parent_replica, r.digest, r.state, r.meta_json,
		       b.captured_at, b.complete, b.provenance
		FROM replicas r
		JOIN batches b ON b.id = r.batch_id
		WHERE r.repo_id = ?
		ORDER BY b.captured_at DESC, r.id DESC
	`, repoID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()

	items := []store.Replica{}
	for rows.Next() {
		var rep store.Replica
		var parent, digest sql.NullString
		var meta string
		var complete int
		if err := rows.Scan(&rep.ID, &rep.BatchID, &rep.RepoID, &rep.Format, &rep.Locator, &parent, &digest, &rep.State, &meta, &rep.CapturedAt, &complete, &rep.Provenance); err != nil {
			writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "快照索引读取失败", "", "", true)
			return
		}
		if parent.Valid {
			v := parent.String
			rep.ParentReplica = &v
		}
		if digest.Valid {
			v := digest.String
			rep.Digest = &v
		}
		rep.MetaJSON = json.RawMessage(meta)
		rep.Complete = complete == 1
		items = append(items, rep)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "快照索引读取失败", "", "", true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handlePatchRepoGrants(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	repoID := r.PathValue("id")
	repo, ownerID, err := s.loadRepoWithOwner(r.Context(), repoID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "repo.grants", repo.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权修改该仓库权限", "", "", false)
		return
	}

	var req struct {
		CanWrite       *bool   `json:"canWrite"`
		CanMaintain    *bool   `json:"canMaintain"`
		WriteRef       *string `json:"writeRef"`
		MaintenanceRef *string `json:"maintenanceRef"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}

	newWrite := repo.CanWrite
	if req.CanWrite != nil {
		newWrite = *req.CanWrite
	}
	newMaint := repo.CanMaintain
	if req.CanMaintain != nil {
		newMaint = *req.CanMaintain
	}
	if newMaint && engine.IsRclone(repo.Locator) {
		writeErr(w, r, http.StatusUnprocessableEntity, "REMOTE_MAINTENANCE_UNAVAILABLE", "暂不支持清理网盘仓库", "canMaintain", "", false)
		return
	}
	writeInt := 0
	if newWrite {
		writeInt = 1
	}
	maintInt := 0
	if newMaint {
		maintInt = 1
	}
	writeRef := repo.WriteRef
	if req.WriteRef != nil {
		writeRef = req.WriteRef
	}
	maintRef := repo.MaintenanceRef
	if req.MaintenanceRef != nil {
		maintRef = req.MaintenanceRef
	}

	_, err = s.db.SQL.ExecContext(r.Context(), `
		UPDATE repositories
		SET can_write=?, can_maintain=?, write_ref=?, maintenance_ref=?, grant_rev=grant_rev+1
		WHERE id=?
	`, writeInt, maintInt, writeRef, maintRef, repoID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.grants", fmt.Sprintf("%s:write=%v,maintain=%v", repoID, newWrite, newMaint), "allow", getReqID(r.Context()))
	updated, _ := s.loadRepo(r.Context(), repoID)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDetachRepository(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	repoID := r.PathValue("id")
	repo, ownerID, err := s.loadRepoWithOwner(r.Context(), repoID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "仓库不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "repo.detach", repo.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权解绑该仓库", "", "", false)
		return
	}

	// Never strand an automatic delivery. A capture that was already running
	// when paused or superseded can still enqueue against its pinned revision.
	now := store.NowMillis()
	var detachedID string
	err = s.db.SQL.QueryRowContext(r.Context(), `UPDATE repositories SET detached_at=? WHERE id=?
		AND NOT EXISTS (SELECT 1 FROM repo_holds WHERE repo_id=repositories.id)
		AND NOT EXISTS (SELECT 1 FROM active_restore_repos WHERE repo_id=repositories.id)
		AND NOT EXISTS (SELECT 1 FROM maintenance_holds WHERE repo_id=repositories.id)
		AND NOT EXISTS (SELECT 1 FROM flow_steps t JOIN flows f ON f.id=t.flow_id
			WHERE t.op='replicate' AND repositories.id IN (t.source_id,t.target_id) AND (
				(f.enabled=1 AND f.active_rev=t.rev) OR
				EXISTS(SELECT 1 FROM flow_runs r WHERE r.flow_id=t.flow_id AND r.rev=t.rev
					AND r.state='running' AND r.trigger_key GLOB 'schedule:*') OR
				EXISTS(SELECT 1 FROM deliveries d WHERE d.flow_id=t.flow_id AND d.rev=t.rev AND d.step_id=t.step_id
					AND d.source_replica_id IS NOT NULL AND d.required=1 AND d.state<>'verified')))
		RETURNING id`, now, repoID).Scan(&detachedID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusConflict, "REPO_BUSY", "仓库仍在使用，请等待任务结束。如有关联的自动复制，请先暂停定时并补传未完成的批次", "", "", true)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.detach", repoID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"id": repoID, "detachedAt": now})
}

func (s *Server) loadRepo(ctx context.Context, id string) (*store.Repository, error) {
	repo, _, err := s.loadRepoWithOwner(ctx, id)
	return repo, err
}

func (s *Server) loadRepoWithOwner(ctx context.Context, id string) (*store.Repository, string, error) {
	var (
		r          store.Repository
		ownerID    string
		nativeID   sql.NullString
		readRef    sql.NullString
		writeRef   sql.NullString
		maintRef   sql.NullString
		secretRef  sql.NullString
		canWrite   int
		canMaint   int
		detachedAt sql.NullInt64
	)
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT r.id, r.endpoint_id, r.name, r.locator, r.physical_key, r.native_id, r.origin,
		       r.read_ref, r.write_ref, r.maintenance_ref, r.secret_ref,
		       r.can_write, r.can_maintain, r.grant_rev, r.detached_at, r.created_at, e.owner_id
		FROM repositories r
		JOIN endpoints e ON e.id = r.endpoint_id
		WHERE r.id=?
	`, id).Scan(
		&r.ID, &r.EndpointID, &r.Name, &r.Locator, &r.PhysicalKey, &nativeID, &r.Origin,
		&readRef, &writeRef, &maintRef, &secretRef,
		&canWrite, &canMaint, &r.GrantRev, &detachedAt, &r.CreatedAt, &ownerID,
	)
	if err != nil {
		return nil, "", err
	}
	if nativeID.Valid {
		v := nativeID.String
		r.NativeID = &v
	}
	if readRef.Valid {
		v := readRef.String
		r.ReadRef = &v
	}
	if writeRef.Valid {
		v := writeRef.String
		r.WriteRef = &v
	}
	if maintRef.Valid {
		v := maintRef.String
		r.MaintenanceRef = &v
	}
	if secretRef.Valid {
		v := secretRef.String
		r.SecretRef = &v
	}
	r.CanWrite = canWrite == 1
	r.CanMaintain = canMaint == 1
	if detachedAt.Valid {
		v := detachedAt.Int64
		r.DetachedAt = &v
	}
	return &r, ownerID, nil
}

func scanRepo(rows *sql.Rows) (*store.Repository, error) {
	var (
		r          store.Repository
		nativeID   sql.NullString
		readRef    sql.NullString
		writeRef   sql.NullString
		maintRef   sql.NullString
		secretRef  sql.NullString
		canWrite   int
		canMaint   int
		detachedAt sql.NullInt64
	)
	if err := rows.Scan(
		&r.ID, &r.EndpointID, &r.Name, &r.Locator, &r.PhysicalKey, &nativeID, &r.Origin,
		&readRef, &writeRef, &maintRef, &secretRef,
		&canWrite, &canMaint, &r.GrantRev, &detachedAt, &r.CreatedAt,
	); err != nil {
		return nil, err
	}
	if nativeID.Valid {
		v := nativeID.String
		r.NativeID = &v
	}
	if readRef.Valid {
		v := readRef.String
		r.ReadRef = &v
	}
	if writeRef.Valid {
		v := writeRef.String
		r.WriteRef = &v
	}
	if maintRef.Valid {
		v := maintRef.String
		r.MaintenanceRef = &v
	}
	if secretRef.Valid {
		v := secretRef.String
		r.SecretRef = &v
	}
	r.CanWrite = canWrite == 1
	r.CanMaintain = canMaint == 1
	if detachedAt.Valid {
		v := detachedAt.Int64
		r.DetachedAt = &v
	}
	return &r, nil
}
