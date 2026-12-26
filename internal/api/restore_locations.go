package api

import (
	"errors"
	"net/http"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/gateway"
	"github.com/ACnoway/duobei/internal/protocol"
)

func restoreDestinationError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case errors.Is(err, gateway.ErrRestoreDevice):
		writeErr(w, r, 409, "RESTORE_DEVICE_UNAVAILABLE", gateway.ErrRestoreDevice.Error(), "targetNodeId", "", false)
	case errors.Is(err, gateway.ErrRestoreActive):
		writeErr(w, r, 409, "RESTORE_DEVICE_BUSY", gateway.ErrRestoreActive.Error(), "targetNodeId", "", true)
	case errors.Is(err, gateway.ErrRestoreDenied):
		writeErr(w, r, 403, "PATH_NOT_ALLOWED", gateway.ErrRestoreDenied.Error(), "targetDir", "", false)
	case errors.Is(err, gateway.ErrRestoreTransfer):
		writeErr(w, r, 502, "RESTORE_DEVICE_FAILED", gateway.ErrRestoreTransfer.Error(), "targetNodeId", "", false)
	default:
		return false
	}
	return true
}

func (s *Server) handleRestoreBrowse(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TargetNodeID string `json:"targetNodeId"`
		Root         string `json:"root"`
		Directory    string `json:"directory"`
		Query        string `json:"query"`
	}
	if decodeJSON(r, &req) != nil || req.Root == "" || len(req.Root) > 4096 || len(req.Directory) > 4096 || len(req.Query) > 256 {
		writeErr(w, r, 400, "INVALID_RESTORE_LOCATION", "请选择有效的恢复目录", "root", "", false)
		return
	}
	ctx := r.Context()
	remote, err := s.gateway.RestoreDestination(ctx, getSession(ctx).UserID, req.TargetNodeID)
	if err != nil {
		restoreDestinationError(w, r, err)
		return
	}
	cmd := protocol.RestoreCommand{Action: "browse", Root: req.Root, Directory: req.Directory, Query: req.Query}
	var listing protocol.RestoreReply
	if remote != nil {
		listing, err = remote.Command(ctx, cmd)
		if err != nil && restoreDestinationError(w, r, err) {
			return
		}
	} else {
		protected, err := s.protectedLocalPaths(ctx)
		if err != nil {
			writeErr(w, r, 500, "RESTORE_BROWSE_FAILED", "暂时无法核对恢复目录权限", "root", "", false)
			return
		}
		listing = agent.BrowseRestore(s.agentCfg, protected, cmd)
	}
	if listing.Code != "ok" {
		restoreDestinationError(w, r, gateway.ErrRestoreDenied)
		return
	}
	writeJSON(w, 200, map[string]any{"items": listing.Items, "truncated": listing.Truncated, "empty": listing.Empty})
}
