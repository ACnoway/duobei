package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/platform"
	"github.com/ACnoway/duobei/internal/relay"
	"github.com/ACnoway/duobei/internal/store"
)

func (s *Server) registerP6Routes() {
	// 6.01 Platform abstraction matrix & service templates
	s.mux.Handle("GET /api/v1/platforms/matrix", s.requireAuth(false, http.HandlerFunc(s.handlePlatformMatrix)))

	// 6.02 & 6.03 Windows / macOS Desktop Agent lifecycle, tray state, permissions & wake reconciliation
	s.mux.Handle("GET /api/v1/desktop/nodes/{id}/state", s.requireAuth(false, http.HandlerFunc(s.handleGetDesktopState)))
	s.mux.Handle("POST /api/v1/desktop/nodes/{id}/state", s.requireAuth(true, http.HandlerFunc(s.handleUpdateDesktopState)))
	s.mux.Handle("POST /api/v1/desktop/nodes/{id}/reconcile", s.requireAuth(true, http.HandlerFunc(s.handleDesktopReconcile)))

	// 6.04 Direct-path diagnostics & user-authorized end-to-end encrypted relay
	s.mux.Handle("POST /api/v1/relay/diagnose", s.requireAuth(true, http.HandlerFunc(s.handleDiagnoseDirectPath)))
	s.mux.Handle("GET /api/v1/relay/routes", s.requireAuth(false, http.HandlerFunc(s.handleListRelayRoutes)))
	s.mux.Handle("POST /api/v1/relay/routes", s.requireAuth(true, http.HandlerFunc(s.handleCreateRelayRoute)))
	s.mux.Handle("PATCH /api/v1/relay/routes/{id}", s.requireAuth(true, http.HandlerFunc(s.handlePatchRelayRoute)))
	s.mux.Handle("POST /api/v1/relay/sessions", s.requireAuth(true, http.HandlerFunc(s.handleOpenRelaySession)))
	s.mux.Handle("POST /api/v1/relay/sessions/{id}/forward", s.requireAuth(true, http.HandlerFunc(s.handleForwardRelayFrame)))
	s.mux.Handle("POST /api/v1/relay/sessions/{id}/close", s.requireAuth(true, http.HandlerFunc(s.handleCloseRelaySession)))
}

// --- 6.01 Platform Matrix ---

func (s *Server) handlePlatformMatrix(w http.ResponseWriter, r *http.Request) {
	cur := platform.Current()
	writeJSON(w, http.StatusOK, map[string]any{
		"currentOs": cur.OS(),
		"platforms": platform.Matrix(),
	})
}

// --- 6.02 & 6.03 Desktop Agent State & Reconciliation ---

func (s *Server) handleGetDesktopState(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	nodeID := r.PathValue("id")
	var ownerID string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id FROM nodes WHERE id=?`, nodeID).Scan(&ownerID); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "节点不存在", "", "", false)
		return
	}
	if ownerID != sess.UserID {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权查看该节点状态", "", "", false)
		return
	}

	var (
		plat, svcMode, trayState, grantedJSON, revokedJSON string
		sleepEpoch, netGen, pendingRec                     int
		lastSleep, lastWake, lastRec                       sql.NullInt64
		updatedAt                                          int64
	)
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT platform, service_mode, tray_state, sleep_epoch, network_gen,
		       granted_paths_json, revoked_paths_json, pending_reconcile,
		       last_sleep_at, last_wake_at, last_reconciled_at, updated_at
		FROM desktop_node_states WHERE node_id=?
	`, nodeID).Scan(&plat, &svcMode, &trayState, &sleepEpoch, &netGen, &grantedJSON, &revokedJSON, &pendingRec, &lastSleep, &lastWake, &lastRec, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]any{
			"nodeId":           nodeID,
			"platform":         platform.OSLinux,
			"serviceMode":      "systemd",
			"trayState":        agent.TrayIdle,
			"sleepEpoch":       0,
			"networkGen":       0,
			"pendingReconcile": false,
			"grantedPaths":     []string{},
			"revokedPaths":     []string{},
		})
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	resp := map[string]any{
		"nodeId":           nodeID,
		"platform":         plat,
		"serviceMode":      svcMode,
		"trayState":        trayState,
		"sleepEpoch":       sleepEpoch,
		"networkGen":       netGen,
		"pendingReconcile": pendingRec == 1,
		"grantedPaths":     json.RawMessage(grantedJSON),
		"revokedPaths":     json.RawMessage(revokedJSON),
		"updatedAt":        updatedAt,
	}
	if lastSleep.Valid {
		resp["lastSleepAt"] = lastSleep.Int64
	}
	if lastWake.Valid {
		resp["lastWakeAt"] = lastWake.Int64
	}
	if lastRec.Valid {
		resp["lastReconciledAt"] = lastRec.Int64
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleUpdateDesktopState(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	nodeID := r.PathValue("id")
	var ownerID string
	var revokedAt sql.NullInt64
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id, revoked_at FROM nodes WHERE id=?`, nodeID).Scan(&ownerID, &revokedAt); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "节点不存在", "", "", false)
		return
	}
	if ownerID != sess.UserID {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权操作该节点", "", "", false)
		return
	}
	if revokedAt.Valid {
		writeErr(w, r, http.StatusConflict, "DEVICE_REVOKED", "该设备已被吊销，拒绝上报桌面状态", "", "", false)
		return
	}

	var req struct {
		Platform     string   `json:"platform"`    // linux | windows | darwin
		ServiceMode  string   `json:"serviceMode"` // systemd | windows_service | macos_launch_agent | foreground
		Event        string   `json:"event"`       // heartbeat | sleep | wake | network_switch | permission_update
		GrantedPaths []string `json:"grantedPaths"`
		RevokedPaths []string `json:"revokedPaths"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Platform == "" {
		req.Platform = platform.OSLinux
	}
	ad, err := platform.ForOS(req.Platform)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "UNSUPPORTED_PLATFORM", err.Error(), "platform", "", false)
		return
	}
	if req.ServiceMode == "" {
		req.ServiceMode = ad.ServiceSpec("duobei", "").Mode
	}

	// Load previous counters if row exists
	var sleepEpoch, netGen, pendingRec int
	var prevTray string = agent.TrayIdle
	var lastSleep, lastWake, lastRec sql.NullInt64
	_ = s.db.SQL.QueryRowContext(r.Context(), `
		SELECT tray_state, sleep_epoch, network_gen, pending_reconcile, last_sleep_at, last_wake_at, last_reconciled_at
		FROM desktop_node_states WHERE node_id=?
	`, nodeID).Scan(&prevTray, &sleepEpoch, &netGen, &pendingRec, &lastSleep, &lastWake, &lastRec)

	now := store.NowMillis()
	trayState := prevTray
	switch req.Event {
	case "sleep":
		sleepEpoch++
		pendingRec = 1
		trayState = agent.TraySleeping
		lastSleep = sql.NullInt64{Int64: now, Valid: true}
	case "wake":
		pendingRec = 1
		trayState = agent.TrayIdle
		lastWake = sql.NullInt64{Int64: now, Valid: true}
	case "network_switch":
		netGen++
		pendingRec = 1
		trayState = agent.TrayNetworkChanged
		lastWake = sql.NullInt64{Int64: now, Valid: true}
	case "permission_update":
		if len(req.RevokedPaths) > 0 {
			trayState = agent.TrayPermissionRevoked
		} else {
			trayState = agent.TrayIdle
		}
	default:
		if len(req.RevokedPaths) > 0 {
			trayState = agent.TrayPermissionRevoked
		} else if trayState == "" {
			trayState = agent.TrayIdle
		}
	}

	if req.GrantedPaths == nil {
		req.GrantedPaths = []string{}
	}
	if req.RevokedPaths == nil {
		req.RevokedPaths = []string{}
	}
	grantedB, _ := json.Marshal(req.GrantedPaths)
	revokedB, _ := json.Marshal(req.RevokedPaths)

	if _, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO desktop_node_states(
			node_id, platform, service_mode, tray_state, sleep_epoch, network_gen,
			granted_paths_json, revoked_paths_json, pending_reconcile,
			last_sleep_at, last_wake_at, last_reconciled_at, updated_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET
			platform=excluded.platform,
			service_mode=excluded.service_mode,
			tray_state=excluded.tray_state,
			sleep_epoch=excluded.sleep_epoch,
			network_gen=excluded.network_gen,
			granted_paths_json=excluded.granted_paths_json,
			revoked_paths_json=excluded.revoked_paths_json,
			pending_reconcile=excluded.pending_reconcile,
			last_sleep_at=excluded.last_sleep_at,
			last_wake_at=excluded.last_wake_at,
			updated_at=excluded.updated_at
	`, nodeID, req.Platform, req.ServiceMode, trayState, sleepEpoch, netGen, string(grantedB), string(revokedB), pendingRec, lastSleep, lastWake, lastRec, now); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"nodeId":           nodeID,
		"platform":         req.Platform,
		"serviceMode":      req.ServiceMode,
		"trayState":        trayState,
		"sleepEpoch":       sleepEpoch,
		"networkGen":       netGen,
		"pendingReconcile": pendingRec == 1,
		"revokedPaths":     req.RevokedPaths,
	})
}

func (s *Server) handleDesktopReconcile(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	nodeID := r.PathValue("id")
	var ownerID string
	var revokedAt sql.NullInt64
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id, revoked_at FROM nodes WHERE id=?`, nodeID).Scan(&ownerID, &revokedAt); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "节点不存在", "", "", false)
		return
	}
	if ownerID != sess.UserID {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权操作该节点", "", "", false)
		return
	}
	if revokedAt.Valid {
		writeErr(w, r, http.StatusConflict, "DEVICE_REVOKED", "设备已吊销，拒绝休眠对账与续租", "", "", false)
		return
	}

	var req struct {
		ReportedSleepEpoch int                         `json:"reportedSleepEpoch"`
		Journal            []agent.LocalAttemptJournal `json:"journal"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}

	// Build server facts for each reported attempt from replicas & attempts tables
	decisions := make([]agent.ReconcileDecision, 0, len(req.Journal))
	for _, j := range req.Journal {
		// The journal is a hint, not proof of completion. Require the exact
		// successful capture and its verified replica in the same statement.
		var released string
		err := s.db.SQL.QueryRowContext(r.Context(), `
			DELETE FROM repo_holds WHERE attempt_id=? AND repo_id=? AND EXISTS (
				SELECT 1 FROM attempts a
				JOIN nodes n ON n.id=a.node_id AND n.revoked_at IS NULL
				JOIN batches b ON b.capture_run=a.step_run_id AND b.complete=1
				JOIN replicas r ON r.batch_id=b.id AND r.repo_id=repo_holds.repo_id
				WHERE a.id=repo_holds.attempt_id AND a.state='succeeded' AND a.node_id=?
				AND n.owner_id=? AND b.id=? AND r.state='verified'
			) RETURNING attempt_id
		`, j.AttemptID, j.RepoID, nodeID, sess.UserID, j.BatchID).Scan(&released)
		if err == nil {
			decisions = append(decisions, agent.ReconcileDecision{
				AttemptID:           j.AttemptID,
				BatchID:             j.BatchID,
				Action:              agent.ReconcileSkipDuplicate,
				ReleaseLock:         true,
				DuplicateSuppressed: true,
				Reason:              "服务端已核实该任务的副本，已抑制重复写入并释放对应锁",
			})
			continue
		}

		// Unconfirmed operation MUST NOT release repo_holds lock!
		decisions = append(decisions, agent.ReconcileDecision{
			AttemptID:           j.AttemptID,
			BatchID:             j.BatchID,
			Action:              agent.ReconcileHoldLockPendingVerify,
			ReleaseLock:         false,
			DuplicateSuppressed: false,
			Reason:              "操作未获服务端确认，保持仓库冲突锁（不释放 repo_holds）直至完成核验",
		})
	}

	now := store.NowMillis()
	_, _ = s.db.SQL.ExecContext(r.Context(), `
		UPDATE desktop_node_states
		SET pending_reconcile=0, last_reconciled_at=?, updated_at=?,
		    tray_state=CASE WHEN revoked_paths_json <> '[]' THEN 'permission_revoked' ELSE 'idle' END
		WHERE node_id=?
	`, now, now, nodeID)
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "desktop.reconcile", nodeID, "ok", getReqID(r.Context()))

	writeJSON(w, http.StatusOK, map[string]any{
		"nodeId":       nodeID,
		"reconciledAt": now,
		"decisions":    decisions,
	})
}

// --- 6.04 Direct-Path Diagnostics & E2EE Optional Relay ---

func (s *Server) handleDiagnoseDirectPath(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetAddr string `json:"targetAddr"`
		TimeoutMs  int    `json:"timeoutMs"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if strings.TrimSpace(req.TargetAddr) == "" {
		writeErr(w, r, http.StatusBadRequest, "MISSING_TARGET", "targetAddr 不能为空", "targetAddr", "", false)
		return
	}
	to := 2 * time.Second
	if req.TimeoutMs > 0 && req.TimeoutMs <= 15000 {
		to = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	diag := relay.DiagnoseDirectPath(r.Context(), req.TargetAddr, to)
	if diag.Denied {
		writeErr(w, r, http.StatusForbidden, "OUTBOUND_DENIED", "服务端出站策略不允许此地址", "targetAddr", "", false)
		return
	}
	writeJSON(w, http.StatusOK, diag)
}

func (s *Server) handleListRelayRoutes(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, owner_id, name, source_node_id, target_node_id, target_addr, enabled,
		       only_on_direct_failure, quota_bytes, used_bytes, max_session_ttl_sec,
		       last_direct_probe_ok, last_direct_probe_at, last_direct_error, created_at
		FROM relay_routes WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []relay.Route{}
	for rows.Next() {
		var rt relay.Route
		var en, onlyFail int
		var lastOK, lastAt sql.NullInt64
		if rows.Scan(&rt.ID, &rt.OwnerID, &rt.Name, &rt.SourceNodeID, &rt.TargetNodeID, &rt.TargetAddr, &en,
			&onlyFail, &rt.QuotaBytes, &rt.UsedBytes, &rt.MaxSessionTTLSec, &lastOK, &lastAt, &rt.LastDirectError, &rt.CreatedAt) == nil {
			rt.Enabled = en == 1
			rt.OnlyOnDirectFailure = onlyFail == 1
			if lastOK.Valid {
				v := lastOK.Int64 == 1
				rt.LastDirectProbeOK = &v
			}
			if lastAt.Valid {
				v := lastAt.Int64
				rt.LastDirectProbeAt = &v
			}
			items = append(items, rt)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateRelayRoute(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name                string `json:"name"`
		SourceNodeID        string `json:"sourceNodeId"`
		TargetNodeID        string `json:"targetNodeId"`
		TargetAddr          string `json:"targetAddr"`
		Enabled             bool   `json:"enabled"`
		OnlyOnDirectFailure *bool  `json:"onlyOnDirectFailure"`
		QuotaBytes          int64  `json:"quotaBytes"`
		MaxSessionTTLSec    int    `json:"maxSessionTtlSec"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if strings.TrimSpace(req.Name) == "" || req.SourceNodeID == "" || req.TargetNodeID == "" || strings.TrimSpace(req.TargetAddr) == "" || req.QuotaBytes <= 0 {
		writeErr(w, r, http.StatusBadRequest, "MISSING_FIELDS", "name、sourceNodeId、targetNodeId、targetAddr 与正数 quotaBytes 均为必填项", "", "", false)
		return
	}
	if !s.requireOwnedNode(w, r, req.SourceNodeID, false) || !s.requireOwnedNode(w, r, req.TargetNodeID, false) {
		return
	}
	onlyFail := 1
	if req.OnlyOnDirectFailure != nil && !*req.OnlyOnDirectFailure {
		onlyFail = 0
	}
	en := 0
	if req.Enabled {
		en = 1
	}
	ttl := req.MaxSessionTTLSec
	if ttl <= 0 {
		ttl = 1800
	}
	id := store.NewID("rrt")
	if _, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO relay_routes(id, owner_id, name, source_node_id, target_node_id, target_addr, enabled, only_on_direct_failure, quota_bytes, used_bytes, max_session_ttl_sec, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
	`, id, sess.UserID, strings.TrimSpace(req.Name), req.SourceNodeID, req.TargetNodeID, strings.TrimSpace(req.TargetAddr), en, onlyFail, req.QuotaBytes, ttl, store.NowMillis()); err != nil {
		writeErr(w, r, http.StatusBadRequest, "RELAY_ROUTE_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "relay_route.create", id, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":                  id,
		"name":                strings.TrimSpace(req.Name),
		"enabled":             req.Enabled,
		"onlyOnDirectFailure": onlyFail == 1,
		"quotaBytes":          req.QuotaBytes,
	})
}

func (s *Server) handlePatchRelayRoute(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	id := r.PathValue("id")
	var req struct {
		Enabled    *bool  `json:"enabled"`
		QuotaBytes *int64 `json:"quotaBytes"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.QuotaBytes != nil && *req.QuotaBytes <= 0 {
		writeErr(w, r, http.StatusBadRequest, "INVALID_QUOTA", "配额必须为正数", "quotaBytes", "", false)
		return
	}
	res, err := s.db.SQL.ExecContext(r.Context(), `UPDATE relay_routes SET enabled=COALESCE(?,enabled), quota_bytes=COALESCE(?,quota_bytes) WHERE id=? AND owner_id=?`, req.Enabled, req.QuotaBytes, id, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "中继路由不存在", "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "relay_route.patch", id, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "updated": true})
}

func (s *Server) handleOpenRelaySession(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		RouteID    string `json:"routeId"`
		TTLSeconds int    `json:"ttlSeconds"`
		QuotaBytes int64  `json:"quotaBytes"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	rSess, diag, err := relay.OpenSession(r.Context(), s.db, sess.UserID, req.RouteID, req.TTLSeconds, req.QuotaBytes)
	if err != nil {
		code := "RELAY_SESSION_DENIED"
		status := http.StatusForbidden
		switch {
		case errors.Is(err, store.ErrNotFound):
			code, status = "NOT_FOUND", http.StatusNotFound
		case errors.Is(err, relay.ErrRelayNotAuthorized):
			code, status = "RELAY_NOT_AUTHORIZED", http.StatusForbidden
		case errors.Is(err, relay.ErrDirectPathHealthy):
			code, status = "DIRECT_PATH_HEALTHY", http.StatusConflict
		case errors.Is(err, relay.ErrRelayQuotaExceeded):
			code, status = "RELAY_QUOTA_EXCEEDED", http.StatusTooManyRequests
		case errors.Is(err, relay.ErrRelayDeviceRevoked):
			code, status = "DEVICE_REVOKED", http.StatusForbidden
		}
		writeErr(w, r, status, code, err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "relay_session.open", rSess.ID, "ok", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{
		"session":         rSess,
		"directDiagnosis": diag,
	})
}

func (s *Server) handleForwardRelayFrame(w http.ResponseWriter, r *http.Request) {
	sessID := r.PathValue("id")
	var req struct {
		SessionToken  string `json:"sessionToken"`
		Seq           int    `json:"seq"`
		CiphertextB64 string `json:"ciphertextB64"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	res, err := relay.ForwardFrame(r.Context(), s.db, getSession(r.Context()).UserID, sessID, req.SessionToken, req.Seq, req.CiphertextB64)
	if err != nil {
		code := "RELAY_FORWARD_FAILED"
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, store.ErrNotFound):
			code, status = "NOT_FOUND", http.StatusNotFound
		case errors.Is(err, relay.ErrRelayQuotaExceeded):
			code, status = "RELAY_QUOTA_EXCEEDED", http.StatusTooManyRequests
		case errors.Is(err, relay.ErrRelayDeviceRevoked):
			code, status = "DEVICE_REVOKED", http.StatusForbidden
		case errors.Is(err, relay.ErrRelaySessionClosed):
			code, status = "RELAY_SESSION_CLOSED", http.StatusConflict
		case errors.Is(err, relay.ErrRelayTokenInvalid):
			code, status = "RELAY_TOKEN_INVALID", http.StatusUnauthorized
		}
		writeErr(w, r, status, code, err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCloseRelaySession(w http.ResponseWriter, r *http.Request) {
	sessID := r.PathValue("id")
	var req struct {
		State string `json:"state"` // completed | interrupted | revoked
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.State == "" {
		req.State = "completed"
	}
	if err := relay.CloseSession(r.Context(), s.db, getSession(r.Context()).UserID, sessID, req.State); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "中继会话不存在或已关闭", "", "", false)
			return
		}
		writeErr(w, r, http.StatusBadRequest, "RELAY_CLOSE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId":        sessID,
		"state":            req.State,
		"retryOnlyThisHop": req.State == "interrupted",
		"storedAsReplica":  false,
	})
}
