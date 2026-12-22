package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/ACnoway/duobei/internal/store"
)

// Only the creating account may track this pairing. Never return a token or its hash.
func (s *Server) handleEnrollmentStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var expires int64
	var used, revoked sql.NullInt64
	var node, name sql.NullString
	err := s.db.SQL.QueryRowContext(r.Context(), `SELECT e.expires_at,e.used_at,n.id,n.name,n.revoked_at
		FROM enrollments e LEFT JOIN nodes n ON n.id=e.node_id AND n.owner_id=e.owner_id
		WHERE e.id=? AND e.owner_id=?`, r.PathValue("id"), getSession(r.Context()).UserID).Scan(&expires, &used, &node, &name, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "接入记录不存在", "", "", false)
		return
	}
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "暂时无法查询接入状态", "", "", true)
		return
	}
	state := "pending"
	switch {
	case used.Valid && (!node.Valid || revoked.Valid):
		state = "revoked"
	case used.Valid && s.gateway.IsOnline(node.String):
		state = "online"
	case used.Valid:
		state = "registered"
	case expires == 0:
		state = "cancelled"
	case expires <= store.NowMillis():
		state = "expired"
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": state, "nodeId": node.String, "nodeName": name.String})
}

func (s *Server) handleCancelEnrollment(w http.ResponseWriter, r *http.Request) {
	id, owner := r.PathValue("id"), getSession(r.Context()).UserID
	// Expire atomically, retaining the audit trail. Never revoke an already enrolled device.
	result, err := s.db.SQL.ExecContext(r.Context(), `UPDATE enrollments SET expires_at=0
		WHERE id=? AND owner_id=? AND used_at IS NULL AND node_id IS NULL AND expires_at>?`, id, owner, store.NowMillis())
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", "撤销接入码失败，请查询当前状态", "", "", true)
		return
	}
	if count, _ := result.RowsAffected(); count == 1 {
		_ = s.db.RecordAudit(r.Context(), owner, "node.enrollment_cancel", id, "allow", getReqID(r.Context()))
	}
	// If a registration won the race, return its real state instead of claiming cancellation.
	s.handleEnrollmentStatus(w, r)
}
