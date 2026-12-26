package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/hooks"
	"github.com/ACnoway/duobei/internal/relay"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func (s *Server) registerP2Routes() {
	// Agent protocol endpoints (device auth, no browser cookie)
	s.mux.HandleFunc("POST /agent/v1/enroll", s.gateway.HandleEnroll)
	s.mux.HandleFunc("GET /agent/v1/connect", s.gateway.HandleConnect)

	// Node enrollment & revocation
	s.mux.Handle("POST /api/v1/nodes/enrollments", s.requireAuth(true, http.HandlerFunc(s.handleCreateEnrollment)))
	s.mux.Handle("GET /api/v1/nodes/enrollments/{id}", s.requireAuth(false, http.HandlerFunc(s.handleEnrollmentStatus)))
	s.mux.Handle("DELETE /api/v1/nodes/enrollments/{id}", s.requireAuth(true, http.HandlerFunc(s.handleCancelEnrollment)))
	s.mux.Handle("POST /api/v1/nodes/{id}/revoke", s.requireAuth(true, http.HandlerFunc(s.handleRevokeNode)))

	s.mux.Handle("GET /api/v1/agents/{id}/captures", s.requireAuth(false, http.HandlerFunc(s.handleRemoteCaptures)))
	s.mux.Handle("POST /api/v1/agents/{id}/captures", s.requireAuth(true, http.HandlerFunc(s.handleRemoteCaptures)))

	// Endpoint live probe (S3/R2, rest-server, Rclone/OneDrive, WebDAV/OpenList, local)
	s.mux.Handle("POST /api/v1/endpoints/{id}/probes", s.requireAuth(true, http.HandlerFunc(s.handleProbeEndpoint)))

	// Versioned Hooks & isolated test execution
	s.mux.Handle("GET /api/v1/hooks", s.requireAuth(false, http.HandlerFunc(s.handleListHooks)))
	s.mux.Handle("POST /api/v1/hooks", s.requireAuth(true, http.HandlerFunc(s.handleCreateHook)))
	s.mux.Handle("POST /api/v1/hooks/{id}/versions", s.requireAuth(true, http.HandlerFunc(s.handleAddHookVersion)))
	s.mux.Handle("POST /api/v1/hooks/{id}/run", s.requireAuth(true, http.HandlerFunc(s.handleRunHook)))

	// Independent Flow Layout (moving cards NEVER bumps flow_versions.rev) & Flow State toggle
	s.mux.Handle("GET /api/v1/flows/{id}/layout", s.requireAuth(false, http.HandlerFunc(s.handleGetFlowLayout)))
	s.mux.Handle("PUT /api/v1/flows/{id}/layout", s.requireAuth(true, http.HandlerFunc(s.handlePutFlowLayout)))
	s.mux.Handle("PATCH /api/v1/flows/{id}/state", s.requireAuth(true, http.HandlerFunc(s.handlePatchFlowState)))

	// Step-run retry & SSE live event stream
	s.mux.Handle("POST /api/v1/step-runs/{id}/retry", s.requireAuth(true, http.HandlerFunc(s.handleRetryStepRun)))
	s.mux.Handle("GET /api/v1/events", s.requireAuth(false, http.HandlerFunc(s.handleSSE)))

	// Webhook notifications
	s.mux.Handle("GET /api/v1/notifications", s.requireAuth(false, http.HandlerFunc(s.handleListNotifications)))
	s.mux.Handle("POST /api/v1/notifications", s.requireAuth(true, http.HandlerFunc(s.handleCreateNotification)))
	s.mux.Handle("POST /api/v1/notifications/tests", s.requireAuth(true, http.HandlerFunc(s.handleTestNotification)))
}

func (s *Server) handleCreateEnrollment(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess := getSession(r.Context())
	var req struct {
		NameHint     string   `json:"nameHint"`
		AllowedRoles []string `json:"allowedRoles"`
		TTLSeconds   int      `json:"ttlSeconds"`
	}
	_ = decodeJSON(r, &req)
	ttl := 10 * time.Minute
	if req.TTLSeconds > 0 && req.TTLSeconds <= 3600 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	enr, err := s.gateway.CreateEnrollment(r.Context(), sess.UserID, req.NameHint, req.AllowedRoles, ttl, getReqID(r.Context()))
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "ENROLL_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusCreated, enr)
}

func (s *Server) handleRevokeNode(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	nodeID := r.PathValue("id")
	node, err := s.loadNode(r.Context(), nodeID)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "节点不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "node.revoke", node.ID, node.OwnerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权吊销该节点", "", "", false)
		return
	}
	if err := s.gateway.RevokeNode(r.Context(), sess.UserID, nodeID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusInternalServerError, "REVOKE_FAILED", err.Error(), "", "", false)
		return
	}
	revokedRelays, _ := relay.RevokeNodeSessions(r.Context(), s.db, nodeID)
	writeJSON(w, http.StatusOK, map[string]any{"id": nodeID, "revoked": true, "revokedRelaySessions": revokedRelays})
}

func (s *Server) handleProbeEndpoint(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	epID := r.PathValue("id")
	var (
		ownerID string
		kind    string
		cfgJSON string
	)
	err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id, kind, config_json FROM endpoints WHERE id=?`, epID).Scan(&ownerID, &kind, &cfgJSON)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "端点不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "endpoint.probe", epID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权探测该端点", "", "", false)
		return
	}

	probe := engine.ProbeEndpoint(r.Context(), kind, json.RawMessage(cfgJSON), "", s.restic.Rclone)
	probeBytes, _ := json.Marshal(probe)
	_, _ = s.db.SQL.ExecContext(r.Context(), `UPDATE endpoints SET probe_json=? WHERE id=?`, string(probeBytes), epID)
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "endpoint.probe", epID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, probe)
}

type hookCreateRequest struct {
	Name           string   `json:"name"`
	NodeID         string   `json:"nodeId"`
	Phase          string   `json:"phase"` // pre, post_success, finally
	Interpreter    string   `json:"interpreter"`
	Args           []string `json:"args"`
	WorkDir        string   `json:"workdir"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
	RunAs          string   `json:"runAs"`
	Body           string   `json:"body"`
}

// Never trust a node reference supplied by a client or a pre-upgrade record.
func (s *Server) requireOwnedNode(w http.ResponseWriter, r *http.Request, id string, localOnly bool) bool {
	var local bool
	err := s.db.SQL.QueryRowContext(r.Context(), `SELECT is_local FROM nodes WHERE id=? AND owner_id=? AND revoked_at IS NULL`, id, getSession(r.Context()).UserID).Scan(&local)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "节点不存在或已吊销", "nodeId", "", false)
		return false
	}
	if localOnly && !local {
		writeErr(w, r, http.StatusNotImplemented, "REMOTE_EXECUTION_UNAVAILABLE", "远程设备暂不支持直接执行，不会改在本机运行", "nodeId", "", false)
		return false
	}
	return true
}

func (s *Server) handleListHooks(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT h.id, h.name, h.node_id, h.phase, h.active_rev, h.created_at,
		       v.digest, v.interpreter, v.workdir, v.timeout_seconds, v.run_as
		FROM hooks h
		JOIN hook_versions v ON v.hook_id = h.id AND v.rev = h.active_rev
		WHERE h.owner_id = ?
		ORDER BY h.created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, nodeID, phase, digest, interp, workdir, runAs string
		var rev, timeout int
		var createdAt int64
		if err := rows.Scan(&id, &name, &nodeID, &phase, &rev, &createdAt, &digest, &interp, &workdir, &timeout, &runAs); err != nil {
			continue
		}
		items = append(items, map[string]any{
			"id": id, "name": name, "nodeId": nodeID, "phase": phase, "activeRev": rev,
			"digest": digest, "interpreter": interp, "workdir": workdir, "timeoutSeconds": timeout,
			"runAs": runAs, "createdAt": createdAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateHook(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定，无法保存脚本", "", "", false)
		return
	}
	var req hookCreateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(req.NodeID) == "" || strings.TrimSpace(req.Body) == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_HOOK", "名称、执行节点与脚本正文不能为空", "", "", false)
		return
	}
	if !s.requireOwnedNode(w, r, req.NodeID, false) {
		return
	}
	if req.Phase == "" {
		req.Phase = "pre"
	}
	if req.Interpreter == "" {
		req.Interpreter = "/bin/sh"
	}
	if req.TimeoutSeconds <= 0 {
		req.TimeoutSeconds = 60
	}

	hookID := store.NewID("hok")
	sum := sha256.Sum256([]byte(req.Body))
	digest := hex.EncodeToString(sum[:])
	argsJSON, _ := json.Marshal(req.Args)
	now := store.NowMillis()

	err := s.vault.WithEnvelopeTx(r.Context(), func(tx *vault.EnvelopeTx) error {
		keyVer, wrapped, sealed, err := tx.Seal(vault.HookTag(hookID, 1), []byte(req.Body))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `
			INSERT INTO hooks(id, owner_id, name, node_id, phase, active_rev, created_at)
			VALUES(?,?,?,?,?,1,?)
		`, hookID, sess.UserID, req.Name, req.NodeID, req.Phase, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(r.Context(), `
			INSERT INTO hook_versions(hook_id, rev, digest, interpreter, args_json, workdir, timeout_seconds, run_as, key_version, wrapped_key, sealed_body, created_at)
			VALUES(?,1,?,?,?,?,?,?,?,?,?,?)
		`, hookID, digest, req.Interpreter, string(argsJSON), req.WorkDir, req.TimeoutSeconds, req.RunAs, keyVer, wrapped, sealed, now)
		return err
	})
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "HOOK_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "hook.create", hookID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{"id": hookID, "rev": 1, "digest": digest})
}

func (s *Server) handleAddHookVersion(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定", "", "", false)
		return
	}
	hookID := r.PathValue("id")
	var req hookCreateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	var ownerID, nodeID string
	var curRev int
	err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id, node_id, active_rev FROM hooks WHERE id=?`, hookID).Scan(&ownerID, &nodeID, &curRev)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "脚本不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "hook.version", hookID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权修改该脚本", "", "", false)
		return
	}

	if !s.requireOwnedNode(w, r, nodeID, false) {
		return
	}
	newRev := curRev + 1
	if req.Interpreter == "" {
		req.Interpreter = "/bin/sh"
	}
	if req.TimeoutSeconds <= 0 {
		req.TimeoutSeconds = 60
	}
	sum := sha256.Sum256([]byte(req.Body))
	digest := hex.EncodeToString(sum[:])
	argsJSON, _ := json.Marshal(req.Args)
	now := store.NowMillis()

	err = s.vault.WithEnvelopeTx(r.Context(), func(tx *vault.EnvelopeTx) error {
		keyVer, wrapped, sealed, err := tx.Seal(vault.HookTag(hookID, newRev), []byte(req.Body))
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `
			INSERT INTO hook_versions(hook_id, rev, digest, interpreter, args_json, workdir, timeout_seconds, run_as, key_version, wrapped_key, sealed_body, created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		`, hookID, newRev, digest, req.Interpreter, string(argsJSON), req.WorkDir, req.TimeoutSeconds, req.RunAs, keyVer, wrapped, sealed, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(r.Context(), `UPDATE hooks SET active_rev=? WHERE id=?`, newRev, hookID)
		return err
	})
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "HOOK_VERSION_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "hook.version", fmt.Sprintf("%s:v%d", hookID, newRev), "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, map[string]any{"id": hookID, "rev": newRev, "digest": digest})
}

func (s *Server) handleRunHook(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定", "", "", false)
		return
	}
	hookID := r.PathValue("id")
	var (
		ownerID, nodeID, phase, interp, argsJSON, workdir, runAs string
		rev, timeout                                             int
	)
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT h.owner_id, h.node_id, h.phase, h.active_rev,
		       v.interpreter, v.args_json, v.workdir, v.timeout_seconds, v.run_as
		FROM hooks h
		JOIN hook_versions v ON v.hook_id = h.id AND v.rev = h.active_rev
		WHERE h.id = ?
	`, hookID).Scan(&ownerID, &nodeID, &phase, &rev, &interp, &argsJSON, &workdir, &timeout, &runAs)
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "脚本不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "hook.run", hookID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权运行该脚本", "", "", false)
		return
	}
	if !s.requireOwnedNode(w, r, nodeID, true) {
		return
	}
	var bodyBytes []byte
	err = s.vault.WithEnvelopeTx(r.Context(), func(tx *vault.EnvelopeTx) error {
		var keyVer int
		var wrapped, sealed []byte
		if err := tx.QueryRowContext(r.Context(), `
			SELECT key_version, wrapped_key, sealed_body FROM hook_versions WHERE hook_id=? AND rev=?
		`, hookID, rev).Scan(&keyVer, &wrapped, &sealed); err != nil {
			return err
		}
		var openErr error
		bodyBytes, openErr = tx.Open(vault.HookTag(hookID, rev), keyVer, wrapped, sealed)
		return openErr
	})
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "VAULT_ERROR", err.Error(), "", "", false)
		return
	}
	var args []string
	_ = json.Unmarshal([]byte(argsJSON), &args)

	res := hooks.RunScript(r.Context(), s.agentCfg.EnableScripts, s.agentCfg.WorkDir, hooks.ScriptSpec{
		HookID: hookID, HookRev: rev, Phase: phase, Interpreter: interp,
		Args: args, Body: string(bodyBytes), WorkDir: workdir, RunAs: runAs, TimeoutSeconds: timeout,
	})

	runID := store.NewID("hrn")
	_, _ = s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO hook_runs(id, attempt_id, hook_id, hook_rev, node_id, phase, state, exit_code, duration_ms, output_excerpt, created_at)
		VALUES(?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, runID, hookID, rev, nodeID, phase, res.State, res.ExitCode, res.DurationMs, res.OutputExcerpt, store.NowMillis())

	decision := "allow"
	if res.State == "rejected" {
		decision = "deny:scripts_disabled_on_node"
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "hook.run", hookID, decision, getReqID(r.Context()))
	if res.State == "rejected" {
		writeErr(w, r, http.StatusForbidden, "SCRIPTS_DISABLED_ON_NODE", res.OutputExcerpt, "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hookRunId": runID, "hookRev": rev, "result": res})
}

func (s *Server) handleGetFlowLayout(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	flowID := r.PathValue("id")
	var ownerID string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id FROM flows WHERE id=?`, flowID).Scan(&ownerID); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "流程不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "flow.layout.read", flowID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权访问流程布局", "", "", false)
		return
	}
	var layoutRev int
	var layoutJSON string
	err := s.db.SQL.QueryRowContext(r.Context(), `SELECT layout_rev, layout_json FROM flow_layouts WHERE flow_id=?`, flowID).Scan(&layoutRev, &layoutJSON)
	if errors.Is(err, sql.ErrNoRows) {
		w.Header().Set("ETag", `"l0"`)
		writeJSON(w, http.StatusOK, map[string]any{"flowId": flowID, "layoutRev": 0, "etag": `"l0"`, "layout": map[string]any{"positions": map[string]any{}}})
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	etag := fmt.Sprintf(`"l%d"`, layoutRev)
	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, map[string]any{"flowId": flowID, "layoutRev": layoutRev, "etag": etag, "layout": json.RawMessage(layoutJSON)})
}

func (s *Server) handlePutFlowLayout(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	flowID := r.PathValue("id")
	var ownerID string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id FROM flows WHERE id=?`, flowID).Scan(&ownerID); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "流程不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "flow.layout.write", flowID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权修改流程布局", "", "", false)
		return
	}

	var req struct {
		Layout json.RawMessage `json:"layout"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if len(req.Layout) == 0 {
		req.Layout = json.RawMessage(`{}`)
	}

	var curRev int
	err := s.db.SQL.QueryRowContext(r.Context(), `SELECT layout_rev FROM flow_layouts WHERE flow_id=?`, flowID).Scan(&curRev)
	if errors.Is(err, sql.ErrNoRows) {
		curRev = 0
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" {
		clean := strings.Trim(ifMatch, `"l`)
		if exp, err := strconv.Atoi(clean); err == nil && exp != curRev {
			writeErr(w, r, http.StatusPreconditionFailed, "LAYOUT_CONFLICT",
				fmt.Sprintf("流程图位置刚被改过，请刷新后重试（本地 l%d，最新 l%d）", exp, curRev), "", "", false)
			return
		}
	}

	newRev := curRev + 1
	_, err = s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO flow_layouts(flow_id, layout_rev, layout_json) VALUES(?,?,?)
		ON CONFLICT(flow_id) DO UPDATE SET layout_rev=excluded.layout_rev, layout_json=excluded.layout_json
	`, flowID, newRev, string(req.Layout))
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	etag := fmt.Sprintf(`"l%d"`, newRev)
	w.Header().Set("ETag", etag)
	writeJSON(w, http.StatusOK, map[string]any{"flowId": flowID, "layoutRev": newRev, "etag": etag, "layout": req.Layout})
}

func (s *Server) handlePatchFlowState(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	flowID := r.PathValue("id")
	var ownerID string
	var activeRev sql.NullInt64
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT owner_id, active_rev FROM flows WHERE id=?`, flowID).Scan(&ownerID, &activeRev); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "流程不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "flow.state", flowID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权修改流程状态", "", "", false)
		return
	}

	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if tag := r.Header.Get("If-Match"); tag != "" && tag != fmtETag(int(activeRev.Int64)) {
		writeErr(w, r, http.StatusPreconditionFailed, "VERSION_CONFLICT", "这个任务已被更新过，请刷新后重试", "", "", false)
		return
	}
	if err := s.runner.SetCaptureEnabled(r.Context(), sess.UserID, flowID, int(activeRev.Int64), req.Enabled, time.Now()); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeErr(w, r, http.StatusPreconditionFailed, "VERSION_CONFLICT", "这个任务已被更新过，请刷新后重试", "", "", false)
		} else {
			writeErr(w, r, http.StatusUnprocessableEntity, "SCHEDULE_UNAVAILABLE", err.Error(), "schedule", "", false)
		}
		return
	}

	// Report affected schedules (pausing never cancels currently running tasks)
	var affected []string
	if activeRev.Valid {
		rows, err := s.db.SQL.QueryContext(r.Context(), `SELECT step_id FROM step_schedules WHERE flow_id=? AND rev=?`, flowID, activeRev.Int64)
		if err == nil {
			for rows.Next() {
				var sid string
				if rows.Scan(&sid) == nil {
					affected = append(affected, sid)
				}
			}
			_ = rows.Close()
		}
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "flow.state", fmt.Sprintf("%s:enabled=%v", flowID, req.Enabled), "allow", getReqID(r.Context()))
	s.broker.Publish("flow.state", map[string]any{"flowId": flowID, "enabled": req.Enabled})
	writeJSON(w, http.StatusOK, map[string]any{"flowId": flowID, "enabled": req.Enabled, "affectedSteps": affected})
}

func (s *Server) handleRetryStepRun(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	stepRunID := r.PathValue("id")
	var flowID, op string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT sr.flow_id, s.op FROM step_runs sr
		JOIN flows f ON f.id=sr.flow_id JOIN flow_steps s ON s.flow_id=sr.flow_id AND s.rev=sr.rev AND s.step_id=sr.step_id
		WHERE sr.id=? AND f.owner_id=?`, stepRunID, sess.UserID).Scan(&flowID, &op); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "步骤运行记录不存在", "", "", false)
		return
	}
	if op != "capture" {
		writeErr(w, r, http.StatusUnprocessableEntity, "RETRY_UNSUPPORTED", "这里只能重试备份步骤；复制步骤请按原批次重新提交", "", "", false)
		return
	}
	res, err := s.runner.TriggerManualCapture(r.Context(), sess.UserID, flowID, "retry:"+stepRunID+":"+store.NewID("r"), getReqID(r.Context()))
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "RETRY_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusAccepted, res)
}

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, name, channel, target_url, events_json, enabled, created_at
		FROM notifications WHERE owner_id=? ORDER BY created_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, channel, targetURL, eventsJSON string
		var enabled int
		var createdAt int64
		if rows.Scan(&id, &name, &channel, &targetURL, &eventsJSON, &enabled, &createdAt) == nil {
			items = append(items, map[string]any{
				"id": id, "name": name, "channel": channel, "targetUrl": targetURL,
				"events": json.RawMessage(eventsJSON), "enabled": enabled == 1, "createdAt": createdAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleCreateNotification(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name      string   `json:"name"`
		TargetURL string   `json:"targetUrl"`
		Events    []string `json:"events"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if strings.TrimSpace(req.TargetURL) == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "MISSING_URL", "请填写 Webhook 地址", "targetUrl", "", false)
		return
	}
	if len(req.Events) == 0 {
		req.Events = []string{"run_failed", "step_failed", "hook_failed"}
	}
	id := store.NewID("cfg")
	evBytes, _ := json.Marshal(req.Events)
	_, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO notifications(id, owner_id, name, channel, target_url, events_json, enabled, created_at)
		VALUES(?,?,?,'webhook',?,?,1,?)
	`, id, sess.UserID, req.Name, req.TargetURL, string(evBytes), store.NowMillis())
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": req.Name, "targetUrl": req.TargetURL})
}

func (s *Server) handleTestNotification(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	dedupe := "test:" + store.NewID("t")
	scheduler.DispatchWebhook(r.Context(), s.db, sess.UserID, "notification.test", dedupe, map[string]any{
		"message": "Duobei webhook connectivity test",
		"actor":   sess.Login,
	})
	writeJSON(w, http.StatusOK, map[string]any{"dispatched": true, "dedupeKey": dedupe})
}

// buildSchedulePreviews computes the next 5 triggers for each scheduled step in a compiled flow.
func buildSchedulePreviews(compiled *flow.CompiledFlow) map[string][]flow.TriggerPreview {
	out := make(map[string][]flow.TriggerPreview)
	tz := compiled.Spec.Defaults.Timezone
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	now := time.Now()
	for _, st := range compiled.Spec.Steps {
		if st.Schedule.Trigger == "" || st.Schedule.Trigger == "manual" || st.Schedule.Trigger == "on_success" {
			continue
		}
		if list, err := flow.NextTriggers(st.Schedule, tz, now, 5); err == nil {
			out[st.ID] = list
		}
	}
	return out
}
