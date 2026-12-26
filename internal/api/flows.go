package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func (s *Server) handlePreviewFlow(w http.ResponseWriter, r *http.Request) {
	var spec flow.FlowSpec
	if err := decodeJSON(r, &spec); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	compiled, err := flow.Compile(spec)
	if err != nil {
		var ve *flow.ValidationError
		if errors.As(err, &ve) {
			writeErr(w, r, http.StatusUnprocessableEntity, ve.Code, ve.Message, ve.Field, ve.StepID, false)
			return
		}
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_FLOW", err.Error(), "", "", false)
		return
	}
	if err := compiled.CheckHooks(r.Context(), s.db.SQL, getSession(r.Context()).UserID); err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_HOOK", flow.ErrInvalidHook.Error(), "steps[0].config.hooks", "", false)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid":            true,
		"order":            compiled.Order,
		"digest":           compiled.Digest,
		"spec":             compiled.Spec,
		"schedulePreviews": buildSchedulePreviews(compiled),
	})
}

func (s *Server) handleCreateFlow(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var spec flow.FlowSpec
	if err := decodeJSON(r, &spec); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	compiled, err := flow.Compile(spec)
	if err != nil {
		var ve *flow.ValidationError
		if errors.As(err, &ve) {
			writeErr(w, r, http.StatusUnprocessableEntity, ve.Code, ve.Message, ve.Field, ve.StepID, false)
			return
		}
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_FLOW", err.Error(), "", "", false)
		return
	}
	flw, rev, err := flow.PublishFlow(r.Context(), s.db, "", sess.UserID, 0, compiled)
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "PUBLISH_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "flow.create", flw.ID, "allow", getReqID(r.Context()))
	w.Header().Set("ETag", fmtETag(rev))
	writeJSON(w, http.StatusCreated, map[string]any{
		"flow":   flw,
		"rev":    rev,
		"digest": compiled.Digest,
		"etag":   fmtETag(rev),
		"steps":  compiled.Spec.Steps,
	})
}

func (s *Server) handleListFlows(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT f.id, f.owner_id, f.name, f.enabled, f.active_rev, v.defaults_json FROM flows f
		JOIN flow_versions v ON v.flow_id=f.id AND v.rev=f.active_rev WHERE f.owner_id=? ORDER BY f.id DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	type flowItem struct {
		store.Flow
		Steps []store.FlowStep `json:"steps"`
	}
	var rawFlows []store.Flow
	for rows.Next() {
		var f store.Flow
		var enabled int
		var defaults string
		if err := rows.Scan(&f.ID, &f.OwnerID, &f.Name, &enabled, &f.ActiveRev, &defaults); err != nil {
			writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "读取流程失败", "", "", false)
			return
		}
		f.Defaults = json.RawMessage(defaults)
		f.Enabled = enabled == 1
		rawFlows = append(rawFlows, f)
	}
	_ = rows.Close()

	items := make([]flowItem, 0, len(rawFlows))
	for _, f := range rawFlows {
		steps, err := s.loadFlowSteps(r.Context(), f.ID, f.ActiveRev)
		if err != nil {
			writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "读取步骤失败", "", "", false)
			return
		}
		items = append(items, flowItem{Flow: f, Steps: steps})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetFlow(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	flowID := r.PathValue("id")
	var f store.Flow
	var enabled int
	var defaults string
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT f.id, f.owner_id, f.name, f.enabled, f.active_rev, v.defaults_json FROM flows f
		JOIN flow_versions v ON v.flow_id=f.id AND v.rev=f.active_rev WHERE f.id=?
	`, flowID).Scan(&f.ID, &f.OwnerID, &f.Name, &enabled, &f.ActiveRev, &defaults)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "流程不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "flow.read", f.ID, f.OwnerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权访问该流程", "", "", false)
		return
	}
	f.Enabled = enabled == 1
	f.Defaults = json.RawMessage(defaults)
	steps, err := s.loadFlowSteps(r.Context(), f.ID, f.ActiveRev)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "读取步骤失败", "", "", false)
		return
	}
	w.Header().Set("ETag", fmtETag(f.ActiveRev))
	writeJSON(w, http.StatusOK, map[string]any{
		"flow":  f,
		"rev":   f.ActiveRev,
		"etag":  fmtETag(f.ActiveRev),
		"steps": steps,
	})
}

func (s *Server) handleUpdateFlow(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	flowID := r.PathValue("id")
	var spec flow.FlowSpec
	if err := decodeJSON(r, &spec); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	compiled, err := flow.Compile(spec)
	if err != nil {
		var ve *flow.ValidationError
		if errors.As(err, &ve) {
			writeErr(w, r, http.StatusUnprocessableEntity, ve.Code, ve.Message, ve.Field, ve.StepID, false)
			return
		}
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_FLOW", err.Error(), "", "", false)
		return
	}

	expectedRev := 0
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" {
		clean := strings.Trim(ifMatch, `"v`)
		if n, err := strconv.Atoi(clean); err == nil {
			expectedRev = n
		}
	}

	flw, rev, err := flow.PublishFlow(r.Context(), s.db, flowID, sess.UserID, expectedRev, compiled)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "流程不存在", "", "", false)
		case errors.Is(err, store.ErrConflict):
			writeErr(w, r, http.StatusPreconditionFailed, "VERSION_CONFLICT", err.Error(), "", "", false)
		default:
			writeErr(w, r, http.StatusUnprocessableEntity, "PUBLISH_FAILED", err.Error(), "", "", false)
		}
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "flow.update", flw.ID, "allow", getReqID(r.Context()))
	w.Header().Set("ETag", fmtETag(rev))
	writeJSON(w, http.StatusOK, map[string]any{
		"flow":   flw,
		"rev":    rev,
		"digest": compiled.Digest,
		"etag":   fmtETag(rev),
		"steps":  compiled.Spec.Steps,
	})
}

func (s *Server) handleTriggerFlowRun(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	if paused, reason := s.SystemPauseState(r.Context()); paused {
		writeErr(w, r, http.StatusLocked, "SYSTEM_PAUSED", "自动备份已暂停，请先确认密钥和设备状态后再恢复（"+reason+"）", "", "", false)
		return
	}
	flowID := r.PathValue("id")
	var req struct {
		TriggerKey string `json:"triggerKey"`
	}
	rawBody, _ := readBodyAndDecode(r, &req)
	idemKey := r.Header.Get("Idempotency-Key")
	route := "POST /api/v1/flows/" + flowID + "/runs"
	if status, ref, handled, err := s.checkIdempotency(r.Context(), sess.UserID, route, idemKey, rawBody); handled {
		if err != nil {
			writeErr(w, r, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "这次请求和之前的重复编号冲突，请重试", "", "", false)
			return
		}
		writeJSON(w, status, map[string]any{"jobId": ref, "statusUrl": "/api/v1/jobs/" + ref})
		return
	}
	bodyHash := ""
	if idemKey != "" {
		_, bodyHash, _, _ = s.checkIdempotency(r.Context(), sess.UserID, route, idemKey, rawBody)
	}

	res, err := s.runner.TriggerManualCapture(r.Context(), sess.UserID, flowID, req.TriggerKey, getReqID(r.Context()))
	if err != nil {
		switch {
		case errors.Is(err, vault.ErrVaultLocked):
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定，请先解锁再运行", "", "", false)
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "流程不存在", "", "", false)
		case errors.Is(err, store.ErrConflict), errors.Is(err, scheduler.ErrNodeSlotExhausted):
			writeErr(w, r, http.StatusConflict, "REPO_BUSY", err.Error(), "", "", true)
		case strings.Contains(err.Error(), "forbidden"):
			writeErr(w, r, http.StatusForbidden, "FORBIDDEN", err.Error(), "", "", false)
		default:
			writeErr(w, r, http.StatusUnprocessableEntity, "RUN_START_FAILED", err.Error(), "", "", false)
		}
		return
	}

	s.saveIdempotency(r.Context(), sess.UserID, route, idemKey, bodyHash, http.StatusAccepted, res.JobID)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"jobId":     res.JobID,
		"runId":     res.RunID,
		"stepRunId": res.StepRunID,
		"attemptId": res.AttemptID,
		"flowRev":   res.FlowRev,
		"statusUrl": "/api/v1/jobs/" + res.JobID,
	})
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT fr.id, fr.flow_id, fr.rev, fr.trigger_key, fr.state, fr.started_at, fr.finished_at, f.name
		FROM flow_runs fr
		JOIN flows f ON f.id = fr.flow_id
		WHERE f.owner_id = ?
		ORDER BY fr.started_at DESC LIMIT 100
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	type runSummary struct {
		store.FlowRun
		FlowName string `json:"flowName"`
	}
	items := []runSummary{}
	for rows.Next() {
		var rs runSummary
		var finished sql.NullInt64
		if err := rows.Scan(&rs.ID, &rs.FlowID, &rs.Rev, &rs.TriggerKey, &rs.State, &rs.StartedAt, &finished, &rs.FlowName); err != nil {
			continue
		}
		if finished.Valid {
			v := finished.Int64
			rs.FinishedAt = &v
		}
		items = append(items, rs)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	runID := r.PathValue("id")
	var fr store.FlowRun
	var ownerID, flowName string
	var finished sql.NullInt64
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT fr.id, fr.flow_id, fr.rev, fr.trigger_key, fr.state, fr.started_at, fr.finished_at, f.owner_id, f.name
		FROM flow_runs fr
		JOIN flows f ON f.id = fr.flow_id
		WHERE fr.id=?
	`, runID).Scan(&fr.ID, &fr.FlowID, &fr.Rev, &fr.TriggerKey, &fr.State, &fr.StartedAt, &finished, &ownerID, &flowName)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "运行记录不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "run.read", fr.ID, ownerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权查看该运行记录", "", "", false)
		return
	}
	if finished.Valid {
		v := finished.Int64
		fr.FinishedAt = &v
	}

	stepRows, _ := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, run_id, flow_id, rev, step_id, state, available_at, input_digest FROM step_runs WHERE run_id=?
	`, runID)
	stepRuns := []store.StepRun{}
	attempts := []store.Attempt{}
	logs := []store.AttemptLog{}
	if stepRows != nil {
		for stepRows.Next() {
			var sr store.StepRun
			var avail sql.NullInt64
			var digest sql.NullString
			if err := stepRows.Scan(&sr.ID, &sr.RunID, &sr.FlowID, &sr.Rev, &sr.StepID, &sr.State, &avail, &digest); err != nil {
				continue
			}
			if avail.Valid {
				v := avail.Int64
				sr.AvailableAt = &v
			}
			if digest.Valid {
				v := digest.String
				sr.InputDigest = &v
			}
			stepRuns = append(stepRuns, sr)
		}
		_ = stepRows.Close()
	}

	for _, sr := range stepRuns {
		arows, err := s.db.SQL.QueryContext(r.Context(), `
			SELECT id, step_run_id, attempt_no, node_id, epoch, lease_until, last_seq, state, result_json
			FROM attempts WHERE step_run_id=? ORDER BY attempt_no ASC
		`, sr.ID)
		if err != nil {
			continue
		}
		for arows.Next() {
			var a store.Attempt
			var resJSON sql.NullString
			if err := arows.Scan(&a.ID, &a.StepRunID, &a.AttemptNo, &a.NodeID, &a.Epoch, &a.LeaseUntil, &a.LastSeq, &a.State, &resJSON); err != nil {
				continue
			}
			if resJSON.Valid {
				a.ResultJSON = json.RawMessage(resJSON.String)
			}
			attempts = append(attempts, a)
		}
		_ = arows.Close()
	}

	for _, a := range attempts {
		lrows, err := s.db.SQL.QueryContext(r.Context(), `
			SELECT id, attempt_id, seq, level, message, created_at FROM attempt_logs WHERE attempt_id=? ORDER BY seq ASC LIMIT 500
		`, a.ID)
		if err != nil {
			continue
		}
		for lrows.Next() {
			var l store.AttemptLog
			if err := lrows.Scan(&l.ID, &l.AttemptID, &l.Seq, &l.Level, &l.Message, &l.CreatedAt); err == nil {
				logs = append(logs, l)
			}
		}
		_ = lrows.Close()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"run":      fr,
		"flowName": flowName,
		"stepRuns": stepRuns,
		"attempts": attempts,
		"logs":     logs,
	})
}

func (s *Server) handleCancelAttempt(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	attemptID := r.PathValue("id")
	cancelled := s.runner.CancelAttempt(attemptID)
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "attempt.cancel", attemptID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, map[string]any{"attemptId": attemptID, "cancelSignalled": cancelled})
}

func (s *Server) handleCreateRestore(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	// Distinguish a legacy omission from an explicit null or empty selection.
	var body struct {
		scheduler.RestoreRequest
		TargetNodeID json.RawMessage `json:"targetNodeId"`
	}
	rawBody, err := readBodyAndDecode(r, &body)
	if err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	req := body.RestoreRequest
	if body.TargetNodeID != nil && (json.Unmarshal(body.TargetNodeID, &req.TargetNodeID) != nil || req.TargetNodeID == "") {
		writeErr(w, r, 422, "INVALID_RESTORE_DEVICE", "请选择有效的恢复设备", "targetNodeId", "", false)
		return
	}
	idemKey := r.Header.Get("Idempotency-Key")
	if status, ref, handled, err := s.checkIdempotency(r.Context(), sess.UserID, "POST /api/v1/restores", idemKey, rawBody); handled {
		if err != nil {
			writeErr(w, r, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "这次恢复请求和之前的参数不一致，请重试", "", "", false)
			return
		}
		writeJSON(w, status, map[string]any{"jobId": ref, "statusUrl": "/api/v1/jobs/" + ref})
		return
	}
	bodyHash := ""
	if idemKey != "" {
		_, bodyHash, _, _ = s.checkIdempotency(r.Context(), sess.UserID, "POST /api/v1/restores", idemKey, rawBody)
	}

	job, err := s.runner.StartRestoreJob(r.Context(), sess.UserID, req, getReqID(r.Context()))
	if err != nil {
		if restoreDestinationError(w, r, err) {
			return
		}
		switch {
		case errors.Is(err, scheduler.ErrRestoreBusy):
			writeErr(w, r, http.StatusConflict, "RESTORE_BUSY", "仓库正在备份或维护中，请稍后再试", "", "", true)
		case errors.Is(err, engine.ErrInvalidSnapshotID):
			writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_SNAPSHOT_ID", "快照编号格式不对，应为 8~64 位十六进制字符", "snapshotId", "", false)
		case errors.Is(err, vault.ErrVaultLocked):
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定，请先解锁再恢复", "", "", false)
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "目标仓库或快照不存在", "", "", false)
		case errors.Is(err, store.ErrConflict):
			writeErr(w, r, http.StatusConflict, "TARGET_NOT_EMPTY", "目标目录不是空的，为避免覆盖已有文件已取消恢复", "targetDir", "", false)
		default:
			writeErr(w, r, http.StatusUnprocessableEntity, "RESTORE_FAILED", err.Error(), "", "", false)
		}
		return
	}
	s.saveIdempotency(r.Context(), sess.UserID, "POST /api/v1/restores", idemKey, bodyHash, http.StatusAccepted, job.ID)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"jobId":     job.ID,
		"state":     job.State,
		"statusUrl": "/api/v1/jobs/" + job.ID,
	})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("id")
	var j store.Job
	var refID, resJSON, errJSON sql.NullString
	var payload string
	err := s.db.SQL.QueryRowContext(r.Context(), `
		SELECT id, kind, state, ref_id, payload_json, result_json, error_json, created_at, updated_at
		FROM jobs WHERE id=? AND (kind<>'restore' OR EXISTS (
			SELECT 1 FROM repositories r JOIN endpoints e ON e.id=r.endpoint_id
			WHERE r.id=jobs.ref_id AND e.owner_id=?))
	`, jobID, getSession(r.Context()).UserID).Scan(&j.ID, &j.Kind, &j.State, &refID, &payload, &resJSON, &errJSON, &j.CreatedAt, &j.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "作业不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	if refID.Valid {
		v := refID.String
		j.RefID = &v
	}
	j.PayloadJSON = json.RawMessage(payload)
	if resJSON.Valid {
		j.ResultJSON = json.RawMessage(resJSON.String)
	}
	if errJSON.Valid {
		j.ErrorJSON = json.RawMessage(errJSON.String)
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) loadFlowSteps(ctx context.Context, flowID string, rev int) ([]store.FlowStep, error) {
	rows, err := s.db.SQL.QueryContext(ctx, `
		SELECT flow_id, rev, step_id, op, runner_id, source_id, target_id, config_json,
		       COALESCE(rule_json,'{"trigger":"manual"}'), next_at, COALESCE(dispatch_error,''),
		       (SELECT count(*) FROM deliveries d WHERE d.flow_id=t.flow_id AND d.rev=t.rev AND d.step_id=t.step_id
		        AND d.source_replica_id IS NOT NULL AND d.state='waiting_window'),
		       (SELECT count(*) FROM deliveries d WHERE d.flow_id=t.flow_id AND d.rev=t.rev AND d.step_id=t.step_id
		        AND d.source_replica_id IS NOT NULL AND d.state='pending'),
		       (SELECT count(*) FROM deliveries d WHERE d.flow_id=t.flow_id AND d.rev=t.rev AND d.step_id=t.step_id
		        AND d.source_replica_id IS NOT NULL AND d.state='failed')
		FROM flow_steps t LEFT JOIN step_schedules USING(flow_id,rev,step_id)
		WHERE flow_id=? AND rev=? ORDER BY step_id ASC
	`, flowID, rev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	steps := []store.FlowStep{}
	for rows.Next() {
		var st store.FlowStep
		var src, tgt sql.NullString
		var cfg, rule string
		if err := rows.Scan(&st.FlowID, &st.Rev, &st.StepID, &st.Op, &st.RunnerID, &src, &tgt, &cfg, &rule, &st.NextAt, &st.DispatchError, &st.WaitingCopies, &st.PendingCopies, &st.FailedCopies); err != nil {
			return nil, err
		}
		st.Schedule = json.RawMessage(rule)
		if src.Valid {
			v := src.String
			st.SourceID = &v
		}
		if tgt.Valid {
			v := tgt.String
			st.TargetID = &v
		}
		st.ConfigJSON = json.RawMessage(cfg)
		st.Requires = []string{}
		steps = append(steps, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range steps {
		drows, err := s.db.SQL.QueryContext(ctx, `
			SELECT requires_id FROM step_dependencies WHERE flow_id=? AND rev=? AND step_id=?
		`, flowID, rev, steps[i].StepID)
		if err != nil {
			return nil, err
		}
		for drows.Next() {
			var req string
			if err := drows.Scan(&req); err != nil {
				_ = drows.Close()
				return nil, err
			}
			steps[i].Requires = append(steps[i].Requires, req)
		}
		if err := drows.Err(); err != nil {
			return nil, err
		}
	}
	return steps, nil
}
