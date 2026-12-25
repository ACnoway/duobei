package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/vault"
)

var captureRequestKey = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func (s *Server) handleRemoteCaptures(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	owner, node := getSession(ctx).UserID, r.PathValue("id")
	var revoked bool
	err := s.db.SQL.QueryRowContext(ctx, `SELECT revoked_at IS NOT NULL FROM nodes WHERE id=? AND owner_id=? AND is_local=0`, node, owner).Scan(&revoked)
	if err != nil || revoked && r.Method == http.MethodPost {
		writeErr(w, r, 404, "NOT_FOUND", "远端设备不存在或已停用", "", "", false)
		return
	}
	if r.Method != http.MethodPost {
		// Resolve a lost POST response by key, never by comparing paths or timestamps.
		var match string
		if key := r.Header.Get("Idempotency-Key"); captureRequestKey.MatchString(key) {
			err = s.db.SQL.QueryRowContext(ctx, `SELECT id FROM remote_captures WHERE owner_id=? AND node_id=? AND request_key=?`, owner, node, key).Scan(&match)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				writeErr(w, r, 500, "READ_FAILED", "无法核对远端备份请求", "", "", false)
				return
			}
		}
		items, err := s.gateway.RecentCaptures(ctx, owner, node)
		if err != nil {
			writeErr(w, r, 500, "READ_FAILED", "无法读取远端备份记录", "", "", false)
			return
		}
		response := map[string]any{"items": items}
		if match != "" {
			response["matchedId"] = match
		}
		writeJSON(w, 200, response)
		return
	}
	var p protocol.CaptureProfile
	key := r.Header.Get("Idempotency-Key")
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if !captureRequestKey.MatchString(key) || dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF || p.Source == "" || p.Repo == "" || p.NativeID == "" {
		writeErr(w, r, 400, "INVALID_CAPTURE", "请提交设备当前的备份配置及唯一请求编号", "", "", false)
		return
	}
	c, err := s.gateway.DispatchCapture(ctx, s.vault, owner, node, key, getReqID(ctx), p)
	switch {
	case errors.Is(err, vault.ErrVaultLocked):
		writeErr(w, r, 423, "VAULT_LOCKED", "密钥库已锁定", "", "", false)
	case err != nil && c.ID != "":
		writeErr(w, r, 503, "CAPTURE_UNCONFIRMED", "提交状态未确认，请刷新备份记录，不要重复提交", "", "", false)
	case err != nil:
		writeErr(w, r, 409, "CAPTURE_CONFLICT", "请检查设备在线状态、备份授权、全局暂停与仓库占用", "", "", false)
	default:
		writeJSON(w, http.StatusAccepted, c)
	}
}
