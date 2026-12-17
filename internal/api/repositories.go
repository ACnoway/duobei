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
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "凭据库已锁定，无法导入仓库", "", "", false)
		return
	}

	var req repoRequest
	rawBody, err := readBodyAndDecode(r, &req)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	idemKey := r.Header.Get("Idempotency-Key")
	if status, ref, handled, err := s.checkIdempotency(r.Context(), sess.UserID, "POST /api/v1/repositories/imports", idemKey, rawBody); handled {
		if err != nil {
			writeErr(w, r, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "相同幂等键提交了不同内容", "", "", false)
			return
		}
		repo, _ := s.loadRepo(r.Context(), ref)
		writeJSON(w, status, repo)
		return
	} else {
		_ = ref
	}
	bodyHash := ""
	if idemKey != "" {
		_, bodyHash, _, _ = s.checkIdempotency(r.Context(), sess.UserID, "POST /api/v1/repositories/imports", idemKey, rawBody)
	}

	req.Locator = strings.TrimSpace(req.Locator)
	if req.Locator == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_LOCATOR", "仓库路径不能为空", "locator", "", false)
		return
	}
	canonPath, err := agent.ValidateAllowedPath(req.Locator, s.agentCfg.AllowedRepos)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "仓库路径不在本机允许的存储根目录内: "+err.Error(), "locator", "", false)
		return
	}

	epID := req.EndpointID
	if epID == "" {
		epID, err = s.ensureLocalEndpoint(r.Context(), sess.UserID)
		if err != nil {
			writeErr(w, r, http.StatusUnprocessableEntity, "NO_LOCAL_NODE", err.Error(), "", "", false)
			return
		}
	}

	password := req.Password
	secretRef := req.SecretRef
	if secretRef != "" && password == "" {
		b, err := s.vault.DecryptCredential(r.Context(), secretRef)
		if err != nil {
			writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_CREDENTIAL", "无法读取指定凭据引用", "secretRef", "", false)
			return
		}
		password = string(b)
	}
	if password == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_PASSWORD", "导入仓库必须提供仓库密码或凭据引用", "password", "", false)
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
	var existingID string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT id FROM repositories WHERE physical_key=?`, physKey).Scan(&existingID); err == nil {
		_, _ = s.db.SQL.ExecContext(r.Context(), `
			INSERT OR IGNORE INTO repository_aliases(endpoint_id, locator, repo_id, created_at) VALUES(?,?,?,?)
		`, epID, req.Locator, existingID, store.NowMillis())
		writeErr(w, r, http.StatusConflict, "REPO_ALREADY_EXISTS", "检测到相同物理仓库已存在（已记录别名，不重复计数）: "+existingID, "locator", "", false)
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

	repoID := store.NewID("rep")
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = filepath.Base(canonPath)
	}
	now := store.NowMillis()

	_, err = s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO repositories(id, endpoint_id, name, locator, physical_key, native_id, origin, secret_ref, can_write, can_maintain, grant_rev, created_at)
		VALUES(?,?,?,?,?,?,'imported',?,0,0,1,?)
	`, repoID, epID, name, canonPath, physKey, cfg.ID, secretRef, now)
	if err != nil {
		writeErr(w, r, http.StatusConflict, "REPO_INSERT_FAILED", err.Error(), "", "", false)
		return
	}

	// Read-only initial snapshot sync (with --no-lock and external cache dir).
	importedCount, _ := s.syncRepoSnapshots(r.Context(), repoID, canonPath, password, true)

	_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.import", repoID, "allow", getReqID(r.Context()))
	s.saveIdempotency(r.Context(), sess.UserID, "POST /api/v1/repositories/imports", idemKey, bodyHash, http.StatusCreated, repoID)

	repo, _ := s.loadRepo(r.Context(), repoID)
	writeJSON(w, http.StatusCreated, map[string]any{
		"repository":        repo,
		"importedSnapshots": importedCount,
	})
}

// handleCreateRepository initializes a new managed Restic repository in an empty directory.
func (s *Server) handleCreateRepository(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "凭据库已锁定，无法新建仓库", "", "", false)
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
	canonPath, err := agent.ValidateAllowedPath(req.Locator, s.agentCfg.AllowedRepos)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "仓库路径不在允许的存储根目录内: "+err.Error(), "locator", "", false)
		return
	}
	if err := agent.CheckEmptyDir(canonPath); err != nil {
		writeErr(w, r, http.StatusConflict, "TARGET_NOT_EMPTY", "新建仓库目标目录必须为空，若要接入已有仓库请使用导入入口", "locator", "", false)
		return
	}

	epID := req.EndpointID
	if epID == "" {
		epID, err = s.ensureLocalEndpoint(r.Context(), sess.UserID)
		if err != nil {
			writeErr(w, r, http.StatusUnprocessableEntity, "NO_LOCAL_NODE", err.Error(), "", "", false)
			return
		}
	}

	password := req.Password
	secretRef := req.SecretRef
	if secretRef != "" && password == "" {
		b, err := s.vault.DecryptCredential(r.Context(), secretRef)
		if err != nil {
			writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_CREDENTIAL", "无法读取指定凭据引用", "secretRef", "", false)
			return
		}
		password = string(b)
	}
	if len(password) < 8 {
		writeErr(w, r, http.StatusUnprocessableEntity, "WEAK_PASSWORD", "新建仓库密码长度至少 8 位", "password", "", false)
		return
	}

	repoID := store.NewID("rep")
	cacheDir := filepath.Join(s.agentCfg.WorkDir, "cache", repoID)
	cfg, err := s.restic.InitManaged(r.Context(), canonPath, password, cacheDir)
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
	items := []store.Repository{}
	for rows.Next() {
		if repo, err := scanRepo(rows); err == nil {
			items = append(items, *repo)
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

	if r.URL.Query().Get("refresh") == "true" {
		if !s.vault.IsUnlocked() {
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "凭据库已锁定，无法刷新远端快照", "", "", false)
			return
		}
		if repo.SecretRef != nil {
			passBytes, err := s.vault.DecryptCredential(r.Context(), *repo.SecretRef)
			if err != nil {
				writeErr(w, r, http.StatusInternalServerError, "VAULT_ERROR", "凭据解密失败", "", "", false)
				return
			}
			readOnly := repo.Origin == "imported" || !repo.CanWrite
			if _, err := s.syncRepoSnapshots(r.Context(), repo.ID, repo.Locator, string(passBytes), readOnly); err != nil {
				writeErr(w, r, http.StatusUnprocessableEntity, "REFRESH_FAILED", err.Error(), "", "", true)
				return
			}
		}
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
			continue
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

	// Check all three kinds of claims atomically with the soft detach.
	now := store.NowMillis()
	var detachedID string
	err = s.db.SQL.QueryRowContext(r.Context(), `UPDATE repositories SET detached_at=? WHERE id=?
		AND NOT EXISTS (SELECT 1 FROM repo_holds WHERE repo_id=repositories.id)
		AND NOT EXISTS (SELECT 1 FROM active_restore_repos WHERE repo_id=repositories.id)
		AND NOT EXISTS (SELECT 1 FROM maintenance_holds WHERE repo_id=repositories.id)
		RETURNING id`, now, repoID).Scan(&detachedID)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusConflict, "REPO_BUSY", "该仓库当前有活动任务，无法解除绑定", "", "", true)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "repo.detach", repoID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"id": repoID, "detachedAt": now})
}

func (s *Server) syncRepoSnapshots(ctx context.Context, repoID, locator, password string, readOnly bool) (int, error) {
	cacheDir := filepath.Join(s.agentCfg.WorkDir, "cache", repoID)
	snaps, err := s.restic.ListSnapshots(ctx, locator, password, cacheDir, readOnly)
	if err != nil {
		return 0, err
	}
	added := 0
	for _, sn := range snaps {
		var exists int
		if err := s.db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM replicas WHERE repo_id=? AND locator=?`, repoID, sn.ID).Scan(&exists); err == nil && exists > 0 {
			continue
		}
		batchID := store.NewID("bat")
		replicaID := store.NewID("rpl")
		capturedAt := parseRFC3339OrMillis(sn.Time)
		metaBytes, _ := json.Marshal(map[string]any{
			"shortId":  sn.ShortID,
			"hostname": sn.Hostname,
			"paths":    sn.Paths,
			"tags":     sn.Tags,
			"username": sn.Username,
		})
		err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO batches(id, flow_id, capture_run, captured_at, complete, provenance)
				VALUES(?, NULL, NULL, ?, 1, 'imported')
			`, batchID, capturedAt); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO replicas(id, batch_id, repo_id, format, locator, state, meta_json)
				VALUES(?,?,?,'restic',?,'imported_readonly',?)
			`, replicaID, batchID, repoID, sn.ID, string(metaBytes))
			return err
		})
		if err == nil {
			added++
		}
	}
	return added, nil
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
