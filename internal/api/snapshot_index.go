package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
)

type repoQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkRepoAccess(ctx context.Context, q repoQuery, owner, endpoint, secret string) error {
	var ok int
	return q.QueryRowContext(ctx, `SELECT 1 FROM endpoints e JOIN nodes n ON n.id=e.node_id
		WHERE e.id=? AND e.owner_id=? AND e.kind='node_local' AND n.owner_id=e.owner_id
		AND n.is_local=1 AND n.revoked_at IS NULL AND (?='' OR EXISTS (
		SELECT 1 FROM credentials c WHERE c.id=? AND c.owner_id=e.owner_id AND c.revoked_at IS NULL))`,
		endpoint, owner, secret, secret).Scan(&ok)
}

// Never probe with one password while persisting a different credential.
func (s *Server) resolveRepoAccess(w http.ResponseWriter, r *http.Request, req repoRequest) (string, string, string, bool) {
	owner := getSession(r.Context()).UserID
	if req.SecretRef != "" && req.Password != "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_CREDENTIAL", "仓库密码和已保存密钥只能填一项", "secretRef", "", false)
		return "", "", "", false
	}
	if req.EndpointID == "" {
		var err error
		req.EndpointID, err = s.ensureLocalEndpoint(r.Context(), owner)
		if err != nil {
			writeErr(w, r, http.StatusUnprocessableEntity, "NO_LOCAL_NODE", "请先启用本机", "", "", false)
			return "", "", "", false
		}
	}
	if err := checkRepoAccess(r.Context(), s.db.SQL, owner, req.EndpointID, req.SecretRef); err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "本机存储或密钥不可用", "", "", false)
		return "", "", "", false
	}
	if req.SecretRef != "" {
		password, err := s.vault.DecryptCredential(r.Context(), req.SecretRef)
		if err != nil {
			writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_CREDENTIAL", "读不到指定的密钥", "secretRef", "", false)
			return "", "", "", false
		}
		req.Password = string(password)
	}
	return req.EndpointID, req.SecretRef, req.Password, true
}

func (s *Server) refreshRepoSnapshots(w http.ResponseWriter, r *http.Request, repo *store.Repository) bool {
	ctx, owner := r.Context(), getSession(r.Context()).UserID
	if !s.vault.IsUnlocked() {
		writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定，暂时无法刷新快照", "", "", false)
		return false
	}
	if repo.DetachedAt != nil || repo.SecretRef == nil || *repo.SecretRef == "" || repo.NativeID == nil || *repo.NativeID == "" {
		writeErr(w, r, http.StatusConflict, "REPO_UNAVAILABLE", "仓库已移除，或者缺少标识和密码", "", "", false)
		return false
	}
	if canon, err := agent.ValidateAllowedPath(repo.Locator, s.agentCfg.AllowedRepos); err != nil || canon != repo.Locator {
		denyLocalPath(w, r, "locator")
		return false
	}
	holder := store.NewID("refresh")
	validate := func(tx *sql.Tx) error {
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM repositories WHERE id=? AND detached_at IS NULL
			AND endpoint_id=? AND locator=? AND native_id=? AND secret_ref=? AND grant_rev=?`,
			repo.ID, repo.EndpointID, repo.Locator, *repo.NativeID, *repo.SecretRef, repo.GrantRev).Scan(&id); err != nil {
			return err
		}
		return checkRepoAccess(ctx, tx, owner, repo.EndpointID, *repo.SecretRef)
	}
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := validate(tx); err != nil {
			return err
		}
		return store.AcquireMaintenanceTx(ctx, tx, repo.ID, holder)
	})
	if errors.Is(err, store.ErrConflict) {
		writeErr(w, r, http.StatusConflict, "REPO_BUSY", "仓库正在使用中，请稍后再刷新", "", "", true)
		return false
	}
	if err != nil {
		writeErr(w, r, http.StatusConflict, "REPO_UNAVAILABLE", "仓库、设备或密码当前不可用", "", "", false)
		return false
	}
	// The external process must never run inside a SQLite transaction.
	committed := false
	defer func() {
		if committed {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := store.ReleaseMaintenance(cleanup, s.db, repo.ID, holder); err != nil {
			log.Printf("[duobei] snapshot refresh %s: check retained hold: %v", holder, err)
		}
	}()
	pass, err := s.vault.DecryptCredential(ctx, *repo.SecretRef)
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_CREDENTIAL", "读不到仓库密码", "", "", false)
		return false
	}
	cache := filepath.Join(s.agentCfg.WorkDir, "cache", repo.ID)
	config, err := s.restic.ProbeReadOnly(ctx, repo.Locator, string(pass), cache)
	if err != nil || config.ID != *repo.NativeID {
		writeErr(w, r, http.StatusConflict, "REPO_IDENTITY_UNCONFIRMED", "没法确认还是原来的仓库，已保留原快照列表", "", "", false)
		return false
	}
	snaps, err := s.restic.ListSnapshots(ctx, repo.Locator, string(pass), cache, repo.Origin == "imported" || !repo.CanWrite)
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "REFRESH_FAILED", "读取快照失败，已保留原列表", "", "", true)
		return false
	}
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := validate(tx); err != nil {
			return err
		}
		if err := indexSnapshots(ctx, tx, repo.ID, snaps); err != nil {
			return err
		}
		return snapshotWrite(tx.ExecContext(ctx, `DELETE FROM maintenance_holds WHERE repo_id=? AND holder_id=?`, repo.ID, holder))
	})
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "REFRESH_FAILED", "更新快照列表失败，已保留原列表", "", "", true)
		return false
	}
	committed = true
	_ = s.db.RecordAudit(ctx, owner, "repo.snapshots.refresh", repo.ID, "allow", getReqID(ctx))
	return true
}

func snapshotWrite(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("snapshot index write did not affect one row")
	}
	return nil
}

func indexSnapshots(ctx context.Context, tx *sql.Tx, repoID string, snaps []engine.Snapshot) error {
	seen := make(map[string]bool, len(snaps))
	for _, sn := range snaps {
		if len(sn.ID) != 64 || engine.ValidateSnapshotID(sn.ID) != nil || seen[sn.ID] {
			return errors.New("invalid or duplicate snapshot ID")
		}
		seen[sn.ID] = true
		captured, err := time.Parse(time.RFC3339Nano, sn.Time)
		if err != nil || captured.IsZero() {
			return errors.New("invalid snapshot time")
		}
		var indexed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM replicas WHERE repo_id=? AND locator=?)`, repoID, sn.ID).Scan(&indexed); err != nil {
			return err
		}
		if indexed {
			continue
		}
		meta, err := json.Marshal(map[string]any{"shortId": sn.ShortID, "hostname": sn.Hostname, "paths": sn.Paths, "tags": sn.Tags, "username": sn.Username})
		if err != nil {
			return err
		}
		batchID := store.NewID("bat")
		if err := snapshotWrite(tx.ExecContext(ctx, `INSERT INTO batches(id,captured_at,complete,provenance)
			VALUES(?,?,1,'imported')`, batchID, captured.UnixMilli())); err != nil {
			return err
		}
		if err := snapshotWrite(tx.ExecContext(ctx, `INSERT INTO replicas(id,batch_id,repo_id,format,locator,state,meta_json)
			VALUES(?,?,?,'restic',?,'imported_readonly',?)`, store.NewID("rpl"), batchID, repoID, sn.ID, string(meta))); err != nil {
			return err
		}
	}
	return nil
}
