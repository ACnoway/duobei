package api

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/archive"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
)

func (s *Server) registerP5Routes() {
	// 5.01 & 5.02 Incremental archive chains & dependency-protected baselines
	s.mux.Handle("GET /api/v1/archive-chains", s.requireAuth(false, http.HandlerFunc(s.handleListArchiveChains)))
	s.mux.Handle("POST /api/v1/archive-chains", s.requireAuth(true, http.HandlerFunc(s.handleCreateArchiveChain)))
	s.mux.Handle("POST /api/v1/archive-chains/{id}/append", s.requireAuth(true, http.HandlerFunc(s.handleAppendArchiveChain)))
	s.mux.Handle("GET /api/v1/archive-chains/{id}/impact", s.requireAuth(false, http.HandlerFunc(s.handleInspectArchiveChainImpact)))
	s.mux.Handle("POST /api/v1/archive-chains/{id}/restore", s.requireAuth(true, http.HandlerFunc(s.handleRestoreArchiveChain)))

	// 5.03 Structured database export/import/health-check templates
	s.mux.Handle("GET /api/v1/db-templates/compat", s.requireAuth(false, http.HandlerFunc(s.handleDBTemplatesCompat)))
	s.mux.Handle("POST /api/v1/db-templates/export", s.requireAuth(true, http.HandlerFunc(s.handleDBTemplateExport)))
	s.mux.Handle("POST /api/v1/db-templates/verify", s.requireAuth(true, http.HandlerFunc(s.handleDBTemplateVerify)))

	// 5.04 Docker named volumes & raw file sync (rclone/rsync) with mirror preview & snapshot repo guard
	s.mux.Handle("POST /api/v1/volumes/rebuild", s.requireAuth(true, http.HandlerFunc(s.handleRebuildDockerVolume)))
	s.mux.Handle("GET /api/v1/sync-jobs", s.requireAuth(false, http.HandlerFunc(s.handleListSyncJobs)))
	s.mux.Handle("POST /api/v1/sync-jobs", s.requireAuth(true, http.HandlerFunc(s.handleCreateSyncJob)))
	s.mux.Handle("POST /api/v1/sync-jobs/{id}/preview", s.requireAuth(true, http.HandlerFunc(s.handlePreviewSyncJob)))
	s.mux.Handle("POST /api/v1/sync-jobs/{id}/execute", s.requireAuth(true, http.HandlerFunc(s.handleExecuteSyncJob)))

	// 5.05 Multi-hop DAG analysis, secret-free templates & read-only historical run replay
	s.mux.Handle("POST /api/v1/flows/analyze-multihop", s.requireAuth(true, http.HandlerFunc(s.handleAnalyzeMultiHop)))
	s.mux.Handle("GET /api/v1/flow-templates", s.requireAuth(false, http.HandlerFunc(s.handleListFlowTemplates)))
	s.mux.Handle("POST /api/v1/flow-templates/export", s.requireAuth(true, http.HandlerFunc(s.handleExportFlowTemplate)))
	s.mux.Handle("POST /api/v1/flow-templates/import", s.requireAuth(true, http.HandlerFunc(s.handleImportFlowTemplate)))
	s.mux.Handle("GET /api/v1/runs/{id}/replay", s.requireAuth(false, http.HandlerFunc(s.handleReplayRun)))

	// 5.06 Restricted agentless SSH sources (pinned host key + allowed paths, zero arbitrary shell)
	s.mux.Handle("GET /api/v1/ssh-sources", s.requireAuth(false, http.HandlerFunc(s.handleListSSHSources)))
	s.mux.Handle("POST /api/v1/ssh-sources", s.requireAuth(true, http.HandlerFunc(s.handleCreateSSHSource)))
	s.mux.Handle("POST /api/v1/ssh-sources/{id}/capture", s.requireAuth(true, http.HandlerFunc(s.handleCaptureSSHSource)))
}

// ensureActiveSigningKey reuses the shared P3 Ed25519 manifest signing key stored encrypted in Vault.
func (s *Server) ensureActiveSigningKey(ctx context.Context, ownerID string) (signerID string, pub ed25519.PublicKey, priv ed25519.PrivateKey, err error) {
	signerID, priv, err = scheduler.EnsureSigningKey(ctx, s.db, s.vault, ownerID)
	if err != nil {
		return "", nil, nil, err
	}
	return signerID, priv.Public().(ed25519.PublicKey), priv, nil
}

// --- 5.01 & 5.02 Incremental Archive Chains ---

func (s *Server) handleListArchiveChains(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, owner_id, repo_id, name, engine, format, full_interval_days, max_incrementals,
		       state, COALESCE(last_full_replica_id,''), last_full_at, COALESCE(latest_replica_id,''),
		       increment_count, base_dir, created_at
		FROM archive_chains WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []archive.ArchiveChain{}
	for rows.Next() {
		var c archive.ArchiveChain
		var lastFullAt sql.NullInt64
		if rows.Scan(&c.ID, &c.OwnerID, &c.RepoID, &c.Name, &c.Engine, &c.Format, &c.FullIntervalDays, &c.MaxIncrementals,
			&c.State, &c.LastFullReplicaID, &lastFullAt, &c.LatestReplicaID, &c.IncrementCount, &c.BaseDir, &c.CreatedAt) == nil {
			if lastFullAt.Valid {
				v := lastFullAt.Int64
				c.LastFullAt = &v
			}
			items = append(items, c)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":          items,
		"duplicityProbe": archive.ProbeDuplicity(r.Context()),
	})
}

func (s *Server) handleCreateArchiveChain(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		RepoID           string `json:"repoId"`
		Name             string `json:"name"`
		Engine           string `json:"engine"`
		Format           string `json:"format"`
		FullIntervalDays int    `json:"fullIntervalDays"`
		MaxIncrementals  int    `json:"maxIncrementals"`
		BaseDir          string `json:"baseDir"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.RepoID == "" || strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.BaseDir) == "" {
		writeErr(w, r, http.StatusBadRequest, "MISSING_FIELDS", "repoId、name、baseDir 均为必填项", "", "", false)
		return
	}
	if req.Engine == "" {
		req.Engine = archive.ChainEngineNativeDelta
	}
	if req.Engine != archive.ChainEngineNativeDelta {
		writeErr(w, r, http.StatusUnprocessableEntity, "UNSUPPORTED_ENGINE", "仅支持 native_delta", "engine", "", false)
		return
	}
	base, err := s.localPath(r.Context(), req.BaseDir, s.agentCfg.AllowedRepos)
	if err != nil {
		denyLocalPath(w, r, "baseDir")
		return
	}
	req.BaseDir = base
	if req.Format == "" {
		req.Format = archive.FormatTarZstAge
	}
	if req.FullIntervalDays <= 0 {
		req.FullIntervalDays = 7
	}
	if req.MaxIncrementals <= 0 {
		req.MaxIncrementals = 6
	}
	id := store.NewID("chn")
	now := store.NowMillis()
	if _, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO archive_chains(id, owner_id, repo_id, name, engine, format, full_interval_days, max_incrementals, state, base_dir, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)
	`, id, sess.UserID, req.RepoID, strings.TrimSpace(req.Name), req.Engine, req.Format, req.FullIntervalDays, req.MaxIncrementals, req.BaseDir, now); err != nil {
		writeErr(w, r, http.StatusBadRequest, "CHAIN_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "archive_chain.create", id, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":               id,
		"repoId":           req.RepoID,
		"name":             strings.TrimSpace(req.Name),
		"engine":           req.Engine,
		"format":           req.Format,
		"fullIntervalDays": req.FullIntervalDays,
		"maxIncrementals":  req.MaxIncrementals,
		"baseDir":          req.BaseDir,
	})
}

func (s *Server) handleAppendArchiveChain(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	chainID := r.PathValue("id")
	var req struct {
		FlowID             string `json:"flowId"`
		BatchID            string `json:"batchId"`
		SourceDir          string `json:"sourceDir"`
		AllowPlaintext     bool   `json:"allowPlaintext"`
		ForceNewBaseline   bool   `json:"forceNewBaseline"`
		MaxPartBytes       int64  `json:"maxPartBytes"`
		AgeRecipientPubKey string `json:"ageRecipientPubKey"`
		RecipientID        string `json:"recipientId"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	var repoID, format, baseDir, chainEngine string
	var fullInterval, maxInc int
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT repo_id, format, full_interval_days, max_incrementals, base_dir, engine
		FROM archive_chains WHERE id=? AND owner_id=?
	`, chainID, sess.UserID).Scan(&repoID, &format, &fullInterval, &maxInc, &baseDir, &chainEngine)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "增量归档链不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}

	if chainEngine != archive.ChainEngineNativeDelta {
		writeErr(w, r, http.StatusUnprocessableEntity, "UNSUPPORTED_ENGINE", "仅支持 native_delta", "engine", "", false)
		return
	}
	baseDir, err = s.chainBase(r.Context(), baseDir, chainID)
	if err != nil {
		denyLocalPath(w, r, "baseDir")
		return
	}
	req.SourceDir, err = s.localPath(r.Context(), req.SourceDir, s.agentCfg.AllowedSources)
	if err != nil {
		denyLocalPath(w, r, "sourceDir")
		return
	}
	signerID, pub, priv, err := s.ensureActiveSigningKey(r.Context(), sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", err.Error(), "", "", false)
		return
	}
	appRes, err := archive.AppendChainVersion(r.Context(), archive.AppendChainSpec{
		ChainID:            chainID,
		BatchID:            req.BatchID,
		SourceDir:          req.SourceDir,
		BaseDir:            baseDir,
		Format:             format,
		AllowPlaintext:     req.AllowPlaintext,
		ForceNewBaseline:   req.ForceNewBaseline,
		FullIntervalDays:   fullInterval,
		MaxIncrementals:    maxInc,
		MaxPartBytes:       req.MaxPartBytes,
		AgeRecipientPubKey: req.AgeRecipientPubKey,
		RecipientID:        req.RecipientID,
		SignerID:           signerID,
		SigningPrivKey:     priv,
	})
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "CHAIN_APPEND_FAILED", err.Error(), "", "", false)
		return
	}
	replicaID, err := archive.RecordChainVersionDB(r.Context(), s.db, chainID, req.FlowID, repoID, appRes)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "archive_chain.append", chainID, fmt.Sprintf("ok:v%d:%s", appRes.Manifest.VersionNo, appRes.Manifest.Kind), getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{
		"replicaId":       replicaID,
		"signerPublicKey": base64.StdEncoding.EncodeToString(pub),
		"result":          appRes,
	})
}

func (s *Server) handleInspectArchiveChainImpact(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	chainID := r.PathValue("id")
	var baseDir string
	if err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT base_dir FROM archive_chains WHERE id=? AND owner_id=?
	`, chainID, sess.UserID).Scan(&baseDir); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "增量归档链不存在", "", "", false)
		return
	}
	baseDir, err := s.chainBase(r.Context(), baseDir, chainID)
	if err != nil {
		denyLocalPath(w, r, "baseDir")
		return
	}
	_, pub, _, err := s.ensureActiveSigningKey(r.Context(), sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", err.Error(), "", "", false)
		return
	}
	readID := s.beginChainRead(w, r, chainID, "", nil)
	if readID == "" {
		return
	}
	report, err := archive.InspectChainImpact(baseDir+"/"+chainID, pub)
	if !s.finishRestoreRead(w, r, readID, err == nil, 0) {
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "CHAIN_INSPECT_FAILED", err.Error(), "", "", false)
		return
	}
	// Reflect degraded state if latest segment is broken
	if report.OverallState != "healthy" {
		_, _ = s.db.SQL.ExecContext(r.Context(), `UPDATE archive_chains SET state='degraded' WHERE id=?`, chainID)
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleRestoreArchiveChain(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	chainID := r.PathValue("id")
	var req struct {
		VersionNo     int    `json:"versionNo"`
		TargetDir     string `json:"targetDir"`
		AgePrivateKey string `json:"agePrivateKey"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	var baseDir string
	if err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT base_dir FROM archive_chains WHERE id=? AND owner_id=?
	`, chainID, sess.UserID).Scan(&baseDir); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "增量归档链不存在", "", "", false)
		return
	}
	baseDir, err := s.chainBase(r.Context(), baseDir, chainID)
	if err != nil {
		denyLocalPath(w, r, "baseDir")
		return
	}
	req.TargetDir, err = s.localPath(r.Context(), req.TargetDir, s.agentCfg.AllowedRestores)
	if err != nil || agent.CheckEmptyDir(req.TargetDir) != nil {
		denyLocalPath(w, r, "targetDir")
		return
	}
	_, pub, _, err := s.ensureActiveSigningKey(r.Context(), sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", err.Error(), "", "", false)
		return
	}
	readID := s.beginChainRead(w, r, chainID, req.TargetDir, &req.VersionNo)
	if readID == "" {
		return
	}
	res, err := archive.RestoreChainVersion(r.Context(), archive.RestoreChainSpec{
		ChainDir:         baseDir + "/" + chainID,
		VersionNo:        req.VersionNo,
		TargetDir:        req.TargetDir,
		TrustedPublicKey: pub,
		AgePrivateKey:    req.AgePrivateKey,
	})
	if !s.finishRestoreRead(w, r, readID, err == nil, 0) {
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "CHAIN_RESTORE_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "archive_chain.restore", chainID, fmt.Sprintf("ok:v%d", req.VersionNo), getReqID(r.Context()))
	writeJSON(w, http.StatusOK, res)
}

// --- 5.03 Database Templates ---

func (s *Server) handleDBTemplatesCompat(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"templates": engine.SupportedDBTemplates(),
	})
}

// Reject removed execution controls rather than silently performing a different operation.
func decodeStrictRequest(w http.ResponseWriter, r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("expected a single JSON request")
	}
	return nil
}

func (s *Server) handleDBTemplateExport(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Engine         string `json:"engine"`
		Host           string `json:"host"`
		Port           int    `json:"port"`
		Username       string `json:"username"`
		Password       string `json:"password"`
		Database       string `json:"database"`
		OutputFile     string `json:"outputFile"`
		TimeoutSeconds int    `json:"timeoutSeconds"`
	}
	if err := decodeStrictRequest(w, r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	output, err := s.localPath(r.Context(), req.OutputFile, s.agentCfg.AllowedRestores)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "导出文件必须位于允许恢复的目录内且不得与受保护路径重叠", "outputFile", "", false)
		return
	}
	res, err := engine.ExportDatabase(r.Context(), engine.DBExportSpec{
		Engine:     req.Engine,
		Host:       req.Host,
		Port:       req.Port,
		Username:   req.Username,
		Password:   req.Password,
		Database:   req.Database,
		OutputFile: output,
		Timeout:    time.Duration(req.TimeoutSeconds) * time.Second,
	})
	if err != nil {
		_ = s.db.RecordAudit(r.Context(), sess.UserID, "db_template.export", req.Database, "abort:export_failed", getReqID(r.Context()))
		writeErr(w, r, http.StatusBadRequest, "DB_EXPORT_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "db_template.export", req.Database, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDBTemplateVerify(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Engine           string `json:"engine"`
		Host             string `json:"host"`
		Port             int    `json:"port"`
		Username         string `json:"username"`
		Password         string `json:"password"`
		TargetDatabase   string `json:"targetDatabase"`
		DumpFile         string `json:"dumpFile"`
		ExpectedContains string `json:"expectedContains"`
		TimeoutSeconds   int    `json:"timeoutSeconds"`
	}
	if err := decodeStrictRequest(w, r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	dump, err := s.localPath(r.Context(), req.DumpFile, s.agentCfg.AllowedSources)
	if err != nil {
		writeErr(w, r, http.StatusForbidden, "PATH_NOT_ALLOWED", "导入文件必须位于允许采集的目录内且不得与受保护路径重叠", "dumpFile", "", false)
		return
	}
	res, err := engine.ImportAndVerifyDatabase(r.Context(), engine.DBImportVerifySpec{
		Engine:           req.Engine,
		Host:             req.Host,
		Port:             req.Port,
		Username:         req.Username,
		Password:         req.Password,
		TargetDatabase:   req.TargetDatabase,
		DumpFile:         dump,
		ExpectedContains: req.ExpectedContains,
		Timeout:          time.Duration(req.TimeoutSeconds) * time.Second,
	})
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "DB_VERIFY_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "db_template.verify", req.TargetDatabase, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, res)
}

// --- 5.04 Docker Named Volumes & Raw File Sync ---

func (s *Server) handleRebuildDockerVolume(w http.ResponseWriter, r *http.Request) {
	if !s.agentCfg.EnableDocker {
		writeErr(w, r, http.StatusForbidden, "DOCKER_DISABLED", "本节点未开启 Docker 操作", "", "", false)
		return
	}
	sess := getSession(r.Context())
	var req struct {
		SourceVolumeName string `json:"sourceVolumeName"`
		TargetVolumeName string `json:"targetVolumeName"`
		ArchiveTar       string `json:"archiveTar"`
	}
	if err := decodeStrictRequest(w, r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	protected, err := s.protectedLocalPaths(r.Context())
	if err != nil {
		denyLocalPath(w, r, "archiveTar")
		return
	}
	res, err := engine.RebuildDockerVolumeToNewName(r.Context(), engine.VolumeRebuildSpec{
		SourceVolumeName: req.SourceVolumeName,
		TargetVolumeName: req.TargetVolumeName,
		ArchiveTar:       req.ArchiveTar,
		AllowedRoots:     s.agentCfg.AllowedSources,
		ProtectedPaths:   protected,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, engine.ErrVolumeOverwriteDenied) {
			status = http.StatusConflict
		}
		writeErr(w, r, status, "VOLUME_REBUILD_DENIED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "docker_volume.rebuild", req.TargetVolumeName, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleListSyncJobs(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, name, COALESCE(runner_id,''), engine, source_path, target_path, mode, crypt_enabled,
		       preview_digest, preview_json, state, last_result_json, created_at
		FROM sync_jobs WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, runnerID, eng, src, tgt, mode, digest, pJSON, state, resJSON string
		var crypt int
		var created int64
		if rows.Scan(&id, &name, &runnerID, &eng, &src, &tgt, &mode, &crypt, &digest, &pJSON, &state, &resJSON, &created) == nil {
			items = append(items, map[string]any{
				"id":               id,
				"name":             name,
				"runnerId":         runnerID,
				"engine":           eng,
				"sourcePath":       src,
				"targetPath":       tgt,
				"mode":             mode,
				"cryptEnabled":     crypt == 1,
				"previewDigest":    digest,
				"preview":          json.RawMessage(pJSON),
				"state":            state,
				"lastResult":       json.RawMessage(resJSON),
				"versionedReplica": false,
				"createdAt":        created,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateSyncJob(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name         string `json:"name"`
		RunnerID     string `json:"runnerId"`
		Engine       string `json:"engine"` // rclone | rsync
		SourcePath   string `json:"sourcePath"`
		TargetPath   string `json:"targetPath"`
		Mode         string `json:"mode"` // copy (default) | mirror
		CryptEnabled bool   `json:"cryptEnabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Mode == "" {
		req.Mode = engine.SyncModeCopy
	}
	if req.Engine == "" {
		req.Engine = engine.SyncEngineRsync
	}
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.SourcePath) == "" || strings.TrimSpace(req.TargetPath) == "" {
		writeErr(w, r, http.StatusBadRequest, "MISSING_FIELDS", "name、sourcePath、targetPath 为必填项", "", "", false)
		return
	}
	if req.CryptEnabled {
		writeErr(w, r, http.StatusUnprocessableEntity, "SYNC_CRYPT_UNSUPPORTED", engine.ErrSyncCryptUnsupported.Error(), "cryptEnabled", "", false)
		return
	}
	src, err := agent.ValidateAllowedPath(req.SourcePath, s.agentCfg.AllowedSources)
	if err != nil {
		denyLocalPath(w, r, "sourcePath")
		return
	}
	dst, err := agent.ValidateAllowedPath(req.TargetPath, s.agentCfg.AllowedRestores)
	if err != nil || agent.CheckNoOverlap([]string{src}, []string{dst}) != nil {
		denyLocalPath(w, r, "targetPath")
		return
	}
	req.SourcePath, req.TargetPath = src, dst
	// Hard guard: snapshot repositories can NEVER be registered as raw file sync directories!
	if err := engine.AssertNotSnapshotRepoPath(r.Context(), s.db, req.SourcePath); err != nil {
		writeErr(w, r, http.StatusConflict, "SNAPSHOT_REPO_FORBIDDEN", err.Error(), "sourcePath", "", false)
		return
	}
	if err := engine.AssertNotSnapshotRepoPath(r.Context(), s.db, req.TargetPath); err != nil {
		writeErr(w, r, http.StatusConflict, "SNAPSHOT_REPO_FORBIDDEN", err.Error(), "targetPath", "", false)
		return
	}

	protected, err := s.protectedLocalPaths(r.Context())
	if err != nil || agent.CheckNoOverlap([]string{src, dst}, protected) != nil {
		denyLocalPath(w, r, "")
		return
	}
	id := store.NewID("syn")
	var runner sql.NullString
	if req.RunnerID != "" {
		runner = sql.NullString{String: req.RunnerID, Valid: true}
	}
	if _, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO sync_jobs(id, owner_id, name, runner_id, engine, source_path, target_path, mode, crypt_enabled, state, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 'idle', ?)
	`, id, sess.UserID, strings.TrimSpace(req.Name), runner, req.Engine, req.SourcePath, req.TargetPath, req.Mode, 0, store.NowMillis()); err != nil {
		writeErr(w, r, http.StatusBadRequest, "SYNC_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "sync_job.create", id, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":               id,
		"name":             strings.TrimSpace(req.Name),
		"engine":           req.Engine,
		"mode":             req.Mode,
		"cryptEnabled":     req.CryptEnabled,
		"versionedReplica": false,
	})
}

func (s *Server) handlePreviewSyncJob(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	id := r.PathValue("id")
	var eng, src, tgt, mode string
	var crypt int
	if err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT engine, source_path, target_path, mode, crypt_enabled FROM sync_jobs WHERE id=? AND owner_id=?
	`, id, sess.UserID).Scan(&eng, &src, &tgt, &mode, &crypt); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "同步任务不存在", "", "", false)
		return
	}
	protected, err := s.protectedLocalPaths(r.Context())
	if err != nil {
		denyLocalPath(w, r, "")
		return
	}
	preview, err := engine.PreviewRawFileSync(r.Context(), s.db, engine.RawSyncSpec{
		AllowedSources:  s.agentCfg.AllowedSources,
		AllowedRestores: s.agentCfg.AllowedRestores,
		ProtectedPaths:  protected,
		Engine:          eng,
		SourcePath:      src,
		TargetPath:      tgt,
		Mode:            mode,
		CryptEnabled:    crypt == 1,
	})
	if err != nil {
		code := "SYNC_PREVIEW_FAILED"
		status := http.StatusBadRequest
		if errors.Is(err, engine.ErrSnapshotRepoForbidden) {
			code = "SNAPSHOT_REPO_FORBIDDEN"
			status = http.StatusConflict
		}
		writeErr(w, r, status, code, err.Error(), "", "", false)
		return
	}
	pj, _ := json.Marshal(preview)
	_, _ = s.db.SQL.ExecContext(r.Context(), `
		UPDATE sync_jobs SET preview_digest=?, preview_json=?, state='previewed' WHERE id=?
	`, preview.Digest, string(pj), id)
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleExecuteSyncJob(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	id := r.PathValue("id")
	var req struct {
		ConfirmedDigest string `json:"confirmedDigest"`
	}
	_ = decodeJSON(r, &req)

	var eng, src, tgt, mode string
	var crypt int
	if err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT engine, source_path, target_path, mode, crypt_enabled FROM sync_jobs WHERE id=? AND owner_id=?
	`, id, sess.UserID).Scan(&eng, &src, &tgt, &mode, &crypt); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "同步任务不存在", "", "", false)
		return
	}
	protected, err := s.protectedLocalPaths(r.Context())
	if err != nil {
		denyLocalPath(w, r, "")
		return
	}
	res, err := engine.ExecuteRawFileSync(r.Context(), s.db, engine.RawSyncSpec{
		AllowedSources:  s.agentCfg.AllowedSources,
		AllowedRestores: s.agentCfg.AllowedRestores,
		ProtectedPaths:  protected,
		Engine:          eng,
		SourcePath:      src,
		TargetPath:      tgt,
		Mode:            mode,
		CryptEnabled:    crypt == 1,
		ConfirmedDigest: req.ConfirmedDigest,
	})
	if err != nil {
		code := "SYNC_EXEC_FAILED"
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, engine.ErrSnapshotRepoForbidden):
			code = "SNAPSHOT_REPO_FORBIDDEN"
			status = http.StatusConflict
		case errors.Is(err, engine.ErrMirrorPreviewRequired):
			code = "MIRROR_PREVIEW_REQUIRED"
			status = http.StatusPreconditionRequired
		case errors.Is(err, engine.ErrMirrorPreviewStale):
			code = "MIRROR_PREVIEW_STALE"
			status = http.StatusConflict
		}
		writeErr(w, r, status, code, err.Error(), "", "", false)
		return
	}
	rj, _ := json.Marshal(res)
	_, _ = s.db.SQL.ExecContext(r.Context(), `
		UPDATE sync_jobs SET state='succeeded', last_result_json=? WHERE id=?
	`, string(rj), id)
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "sync_job.execute", id, "ok:"+mode, getReqID(r.Context()))
	writeJSON(w, http.StatusOK, res)
}

// --- 5.05 Multi-Hop DAG, Secret-Free Templates & Read-Only Replay ---

func (s *Server) handleAnalyzeMultiHop(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Spec           flow.FlowSpec `json:"spec"`
		CompletedSteps []string      `json:"completedSteps,omitempty"`
		FailedStepID   string        `json:"failedStepId,omitempty"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	compiled, err := flow.Compile(req.Spec)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "FLOW_INVALID", err.Error(), "", "", false)
		return
	}
	analysis, err := flow.AnalyzeMultiHop(compiled)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "MULTIHOP_INVALID", err.Error(), "", "", false)
		return
	}
	resp := map[string]any{
		"digest":   compiled.Digest,
		"analysis": analysis,
	}
	if req.FailedStepID != "" {
		done := make(map[string]bool, len(req.CompletedSteps))
		for _, id := range req.CompletedSteps {
			done[id] = true
		}
		plan, err := flow.PlanPartialRetry(compiled, done, req.FailedStepID)
		if err != nil {
			writeErr(w, r, http.StatusBadRequest, "RETRY_PLAN_INVALID", err.Error(), "", "", false)
			return
		}
		resp["partialRetryPlan"] = plan
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListFlowTemplates(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, name, description, template_json, created_at
		FROM flow_templates WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, desc, tJSON string
		var created int64
		if rows.Scan(&id, &name, &desc, &tJSON, &created) == nil {
			items = append(items, map[string]any{
				"id":          id,
				"name":        name,
				"description": desc,
				"template":    json.RawMessage(tJSON),
				"createdAt":   created,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleExportFlowTemplate(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name        string        `json:"name"`
		Description string        `json:"description"`
		Spec        flow.FlowSpec `json:"spec"`
		Save        bool          `json:"save"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Name != "" && req.Spec.Name == "" {
		req.Spec.Name = req.Name
	}
	tpl, err := flow.ExportSecretFreeTemplate(req.Spec, req.Description)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "TEMPLATE_EXPORT_FAILED", err.Error(), "", "", false)
		return
	}
	tplID := ""
	if req.Save {
		tplID = store.NewID("tpl")
		b, _ := json.Marshal(tpl)
		if _, err := s.db.SQL.ExecContext(r.Context(), `
			INSERT INTO flow_templates(id, owner_id, name, description, template_json, created_at)
			VALUES(?, ?, ?, ?, ?, ?)
		`, tplID, sess.UserID, tpl.Name, tpl.Description, string(b), store.NowMillis()); err != nil {
			writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
			return
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":       tplID,
		"template": tpl,
	})
}

func (s *Server) handleImportFlowTemplate(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Template flow.FlowTemplate `json:"template"`
		Bindings map[string]string `json:"bindings"`
		Publish  bool              `json:"publish"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	compiled, analysis, err := flow.ImportFlowTemplate(req.Template, req.Bindings)
	if err != nil {
		code := "TEMPLATE_IMPORT_FAILED"
		if errors.Is(err, flow.ErrTemplateContainsSecret) {
			code = "TEMPLATE_CONTAINS_SECRET"
		}
		writeErr(w, r, http.StatusBadRequest, code, err.Error(), "", "", false)
		return
	}
	resp := map[string]any{
		"compiled": map[string]any{
			"spec":   compiled.Spec,
			"order":  compiled.Order,
			"digest": compiled.Digest,
		},
		"analysis": analysis,
	}
	if req.Publish {
		flw, rev, err := flow.PublishFlow(r.Context(), s.db, "", sess.UserID, 0, compiled)
		if err != nil {
			writeErr(w, r, http.StatusBadRequest, "FLOW_PUBLISH_FAILED", err.Error(), "", "", false)
			return
		}
		resp["flow"] = flw
		resp["rev"] = rev
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleReplayRun(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	runID := r.PathValue("id")
	replay, err := flow.BuildRunReplay(r.Context(), s.db, runID, sess.UserID)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "历史运行记录不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, replay)
}

// --- 5.06 Restricted Agentless SSH Sources ---

func (s *Server) handleListSSHSources(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, name, host, port, username, host_key_fingerprint, allowed_paths_json,
		       COALESCE(cred_ref,''), template, status, last_error, last_verified_at, created_at
		FROM ssh_sources WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, host, user, fp, pathsJSON, credRef, tpl, status, lastErr string
		var port int
		var lastVer sql.NullInt64
		var created int64
		if rows.Scan(&id, &name, &host, &port, &user, &fp, &pathsJSON, &credRef, &tpl, &status, &lastErr, &lastVer, &created) == nil {
			item := map[string]any{
				"id":                 id,
				"name":               name,
				"host":               host,
				"port":               port,
				"username":           user,
				"hostKeyFingerprint": fp,
				"allowedPaths":       json.RawMessage(pathsJSON),
				"credRef":            credRef,
				"template":           tpl,
				"status":             status,
				"lastError":          lastErr,
				"createdAt":          created,
			}
			if lastVer.Valid {
				item["lastVerifiedAt"] = lastVer.Int64
			}
			items = append(items, item)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateSSHSource(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name               string   `json:"name"`
		Host               string   `json:"host"`
		Port               int      `json:"port"`
		Username           string   `json:"username"`
		HostKeyFingerprint string   `json:"hostKeyFingerprint"`
		AllowedPaths       []string `json:"allowedPaths"`
		CredRef            string   `json:"credRef"`
		Password           string   `json:"password"`      // stored encrypted in vault if provided
		PrivateKeyPEM      string   `json:"privateKeyPem"` // stored encrypted in vault if provided
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Port <= 0 {
		req.Port = 22
	}
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.Host) == "" || strings.TrimSpace(req.Username) == "" || strings.TrimSpace(req.HostKeyFingerprint) == "" || len(req.AllowedPaths) == 0 {
		writeErr(w, r, http.StatusBadRequest, "MISSING_FIELDS", "name、host、username、hostKeyFingerprint 与 allowedPaths 均为必填项", "", "", false)
		return
	}
	for _, p := range req.AllowedPaths {
		if _, err := engine.ValidateRestrictedSSHPath([]string{p}, p); err != nil {
			writeErr(w, r, http.StatusBadRequest, "INVALID_ALLOWED_PATH", err.Error(), "allowedPaths", "", false)
			return
		}
	}

	credRef := req.CredRef
	if credRef == "" && (req.PrivateKeyPEM != "" || req.Password != "") {
		if !s.vault.IsUnlocked() {
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "保险库已锁定，无法加密保存 SSH 凭据", "", "", false)
			return
		}
		payload, _ := json.Marshal(map[string]string{
			"privateKeyPem": req.PrivateKeyPEM,
			"password":      req.Password,
		})
		cred, err := s.vault.CreateCredential(r.Context(), sess.UserID, "ssh-"+strings.TrimSpace(req.Name), "ssh_restricted", payload)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, "CRED_STORE_FAILED", err.Error(), "", "", false)
			return
		}
		credRef = cred.ID
	}

	pathsBytes, _ := json.Marshal(req.AllowedPaths)
	id := store.NewID("ssh")
	var credNull sql.NullString
	if credRef != "" {
		credNull = sql.NullString{String: credRef, Valid: true}
	}
	if _, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO ssh_sources(id, owner_id, name, host, port, username, host_key_fingerprint, allowed_paths_json, cred_ref, template, status, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 'tar_stream', 'active', ?)
	`, id, sess.UserID, strings.TrimSpace(req.Name), strings.TrimSpace(req.Host), req.Port, strings.TrimSpace(req.Username), strings.TrimSpace(req.HostKeyFingerprint), string(pathsBytes), credNull, store.NowMillis()); err != nil {
		writeErr(w, r, http.StatusBadRequest, "SSH_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "ssh_source.create", id, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":                 id,
		"name":               strings.TrimSpace(req.Name),
		"host":               strings.TrimSpace(req.Host),
		"port":               req.Port,
		"hostKeyFingerprint": strings.TrimSpace(req.HostKeyFingerprint),
		"allowedPaths":       req.AllowedPaths,
		"status":             "active",
	})
}

func (s *Server) handleCaptureSSHSource(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	id := r.PathValue("id")
	var req struct {
		RequestedPath string `json:"requestedPath"`
		DestDir       string `json:"destDir"`
		TimeoutSec    int    `json:"timeoutSeconds"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}

	var host, user, fp, pathsJSON, status string
	var port int
	var credRef sql.NullString
	if err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT host, port, username, host_key_fingerprint, allowed_paths_json, cred_ref, status
		FROM ssh_sources WHERE id=? AND owner_id=?
	`, id, sess.UserID).Scan(&host, &port, &user, &fp, &pathsJSON, &credRef, &status); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "受限 SSH 源不存在", "", "", false)
		return
	}
	if status == "paused_host_key_changed" {
		writeErr(w, r, http.StatusConflict, "SSH_HOST_KEY_PAUSED", "该 SSH 源因主机公钥变化已暂停，请核验后重新固定指纹", "", "", false)
		return
	}

	var allowed []string
	_ = json.Unmarshal([]byte(pathsJSON), &allowed)
	if _, err := engine.ValidateRestrictedSSHPath(allowed, req.RequestedPath); err != nil {
		writeErr(w, r, http.StatusForbidden, "SSH_POLICY_DENIED", err.Error(), "requestedPath", "", false)
		return
	}
	dest, err := s.localPath(r.Context(), req.DestDir, s.agentCfg.AllowedRestores)
	if err != nil || agent.CheckEmptyDir(dest) != nil {
		denyLocalPath(w, r, "destDir")
		return
	}

	var privKeyPEM []byte
	var sshPass string
	if credRef.Valid && credRef.String != "" {
		if !s.vault.IsUnlocked() {
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "保险库已锁定，无法解密 SSH 凭据", "", "", false)
			return
		}
		raw, err := s.vault.DecryptCredential(r.Context(), credRef.String)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, "CRED_DECRYPT_FAILED", err.Error(), "", "", false)
			return
		}
		var creds struct {
			PrivateKeyPEM string `json:"privateKeyPem"`
			Password      string `json:"password"`
		}
		_ = json.Unmarshal(raw, &creds)
		privKeyPEM = []byte(creds.PrivateKeyPEM)
		sshPass = creds.Password
	}

	res, err := engine.CaptureRestrictedSSH(r.Context(), engine.RestrictedSSHSpec{
		Host:               host,
		Port:               port,
		Username:           user,
		PrivateKeyPEM:      privKeyPEM,
		Password:           sshPass,
		HostKeyFingerprint: fp,
		AllowedPaths:       allowed,
		RequestedPath:      req.RequestedPath,
		DestDir:            dest,
		Timeout:            time.Duration(req.TimeoutSec) * time.Second,
	})
	if err != nil {
		switch {
		case errors.Is(err, engine.ErrSSHHostKeyChanged):
			_, _ = s.db.SQL.ExecContext(r.Context(), `
				UPDATE ssh_sources SET status='paused_host_key_changed', last_error=? WHERE id=?
			`, err.Error(), id)
			_ = s.db.RecordAudit(r.Context(), sess.UserID, "ssh_source.capture", id, "deny:host_key_changed", getReqID(r.Context()))
			writeErr(w, r, http.StatusConflict, "SSH_HOST_KEY_CHANGED", err.Error(), "", "", false)
			return
		case errors.Is(err, engine.ErrSSHSourceOffline):
			_, _ = s.db.SQL.ExecContext(r.Context(), `
				UPDATE ssh_sources SET status='offline', last_error=? WHERE id=?
			`, err.Error(), id)
			writeErr(w, r, http.StatusBadGateway, "SSH_SOURCE_OFFLINE", err.Error(), "", "", true)
			return
		case errors.Is(err, engine.ErrSSHPathNotAllowed), errors.Is(err, engine.ErrSSHArbitraryShell):
			writeErr(w, r, http.StatusForbidden, "SSH_POLICY_DENIED", err.Error(), "requestedPath", "", false)
			return
		default:
			writeErr(w, r, http.StatusBadRequest, "SSH_CAPTURE_FAILED", err.Error(), "", "", false)
			return
		}
	}

	_, _ = s.db.SQL.ExecContext(r.Context(), `
		UPDATE ssh_sources SET status='active', last_error='', last_verified_at=? WHERE id=?
	`, store.NowMillis(), id)
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "ssh_source.capture", id, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, res)
}
