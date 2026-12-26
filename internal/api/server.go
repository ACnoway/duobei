package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/gateway"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
	"github.com/ACnoway/duobei/internal/version"
)

const sessionCookieName = "duobei_session"

type ErrorResponse struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Field     string `json:"field,omitempty"`
	StepID    string `json:"stepId,omitempty"`
	RequestID string `json:"requestId"`
	Retryable bool   `json:"retryable"`
}

type Server struct {
	authBudget authBudget
	db         *store.DB
	auth     *auth.Service
	vault    *vault.Vault
	restic   *engine.ResticEngine
	runner   *scheduler.Runner
	gateway  *gateway.Gateway
	broker   *EventBroker
	agentCfg   agent.Config
	webFS      fs.FS
	mux      *http.ServeMux
}

func NewServer(db *store.DB, authSvc *auth.Service, v *vault.Vault, restic *engine.ResticEngine, runner *scheduler.Runner, agentCfg agent.Config, webFS fs.FS) *Server {
	gw := gateway.New(db, "duobei-server")
	if runner != nil {
		runner.SetRestoreGateway(gw)
	}
	broker := NewEventBroker()
	gw.SetEventBroadcaster(broker.Publish)
	s := &Server{
		db:       db,
		auth:     authSvc,
		vault:    v,
		restic:   restic,
		runner:   runner,
		gateway:  gw,
		broker:   broker,
		agentCfg: agentCfg,
		webFS:    webFS,
		mux:      http.NewServeMux(),
	}
	s.registerRoutes()
	s.registerP2Routes()
	s.registerP3Routes()
	s.registerP4Routes()
	s.registerP5Routes()
	s.registerP6Routes()
	return s
}

func (s *Server) Gateway() *gateway.Gateway {
	return s.gateway
}

func (s *Server) Broker() *EventBroker {
	return s.broker
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqID := r.Header.Get("X-Request-Id")
	if reqID == "" {
		reqID = store.NewID("req")
	}
	w.Header().Set("X-Request-Id", reqID)
	ctx := context.WithValue(r.Context(), ctxReqIDKey{}, reqID)
	s.mux.ServeHTTP(w, r.WithContext(ctx))
}

type (
	ctxReqIDKey   struct{}
	ctxSessionKey struct{}
)

func getReqID(ctx context.Context) string {
	v, _ := ctx.Value(ctxReqIDKey{}).(string)
	return v
}

func getSession(ctx context.Context) *auth.Session {
	v, _ := ctx.Value(ctxSessionKey{}).(*auth.Session)
	return v
}

func (s *Server) registerRoutes() {
	// Public routes
	s.mux.HandleFunc("GET /api/v1/healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /api/v1/system", s.handleSystem)
	s.mux.HandleFunc("POST /api/v1/setup", s.handleSetup)
	s.mux.HandleFunc("POST /api/v1/sessions", s.handleLogin)

	// Authenticated routes
	s.mux.Handle("DELETE /api/v1/sessions/current", s.requireAuth(true, http.HandlerFunc(s.handleLogout)))
	s.mux.Handle("GET /api/v1/auth/me", s.requireAuth(false, http.HandlerFunc(s.handleMe)))

	// Vault
	s.mux.Handle("POST /api/v1/vault/unlock", s.requireAuth(true, http.HandlerFunc(s.handleVaultUnlock)))
	s.mux.Handle("POST /api/v1/vault/lock", s.requireAuth(true, http.HandlerFunc(s.handleVaultLock)))
	s.mux.Handle("POST /api/v1/vault/mode", s.requireAuth(true, http.HandlerFunc(s.handleVaultMode)))
	s.mux.Handle("POST /api/v1/vault/rotate", s.requireAuth(true, http.HandlerFunc(s.handleVaultRotate)))

	// Nodes
	s.mux.Handle("POST /api/v1/nodes/local", s.requireAuth(true, http.HandlerFunc(s.handleEnableLocalNode)))
	s.mux.Handle("GET /api/v1/nodes", s.requireAuth(false, http.HandlerFunc(s.handleListNodes)))
	s.mux.Handle("GET /api/v1/nodes/{id}", s.requireAuth(false, http.HandlerFunc(s.handleGetNode)))

	// Credentials
	s.mux.Handle("POST /api/v1/credentials", s.requireAuth(true, http.HandlerFunc(s.handleCreateCredential)))
	s.mux.Handle("GET /api/v1/credentials", s.requireAuth(false, http.HandlerFunc(s.handleListCredentials)))
	s.mux.Handle("PUT /api/v1/credentials/{id}", s.requireAuth(true, http.HandlerFunc(s.handleUpdateCredential)))

	// Endpoints
	s.mux.Handle("POST /api/v1/endpoints", s.requireAuth(true, http.HandlerFunc(s.handleCreateEndpoint)))
	s.mux.Handle("GET /api/v1/endpoints", s.requireAuth(false, http.HandlerFunc(s.handleListEndpoints)))

	// Repositories
	s.mux.Handle("GET /api/v1/repository-locations", s.requireAuth(false, http.HandlerFunc(s.handleRepositoryLocations)))
	s.mux.Handle("POST /api/v1/rclone/install", s.requireAuth(true, http.HandlerFunc(s.handleInstallRclone)))
	s.mux.Handle("POST /api/v1/rclone/connections", s.requireAuth(true, http.HandlerFunc(s.handleSaveCloud)))
	s.mux.Handle("PUT /api/v1/rclone/connections", s.requireAuth(true, http.HandlerFunc(s.handleSaveCloud)))
	s.mux.Handle("POST /api/v1/repository-locations/browse", s.requireAuth(true, http.HandlerFunc(s.handleBrowseRepositoryLocation)))
	s.mux.Handle("POST /api/v1/repositories/imports", s.requireAuth(true, http.HandlerFunc(s.handleImportRepository)))
	s.mux.Handle("POST /api/v1/repositories", s.requireAuth(true, http.HandlerFunc(s.handleCreateRepository)))
	s.mux.Handle("GET /api/v1/repositories", s.requireAuth(false, http.HandlerFunc(s.handleListRepositories)))
	s.mux.Handle("GET /api/v1/repositories/{id}", s.requireAuth(false, http.HandlerFunc(s.handleGetRepository)))
	s.mux.Handle("GET /api/v1/repositories/{id}/snapshots", s.requireAuth(false, http.HandlerFunc(s.handleListRepoSnapshots)))
	s.mux.Handle("POST /api/v1/repositories/{id}/snapshots/refresh", s.requireAuth(true, http.HandlerFunc(s.handleListRepoSnapshots)))
	s.mux.Handle("PATCH /api/v1/repositories/{id}/grants", s.requireAuth(true, http.HandlerFunc(s.handlePatchRepoGrants)))
	s.mux.Handle("POST /api/v1/repositories/{id}/detach", s.requireAuth(true, http.HandlerFunc(s.handleDetachRepository)))

	// Flows, Runs, Restores, Jobs, Audit
	s.mux.Handle("POST /api/v1/flows/preview", s.requireAuth(true, http.HandlerFunc(s.handlePreviewFlow)))
	s.mux.Handle("POST /api/v1/flows", s.requireAuth(true, http.HandlerFunc(s.handleCreateFlow)))
	s.mux.Handle("GET /api/v1/flows", s.requireAuth(false, http.HandlerFunc(s.handleListFlows)))
	s.mux.Handle("GET /api/v1/flows/{id}", s.requireAuth(false, http.HandlerFunc(s.handleGetFlow)))
	s.mux.Handle("PUT /api/v1/flows/{id}", s.requireAuth(true, http.HandlerFunc(s.handleUpdateFlow)))
	s.mux.Handle("POST /api/v1/flows/{id}/runs", s.requireAuth(true, http.HandlerFunc(s.handleTriggerFlowRun)))

	s.mux.Handle("GET /api/v1/runs", s.requireAuth(false, http.HandlerFunc(s.handleListRuns)))
	s.mux.Handle("GET /api/v1/runs/{id}", s.requireAuth(false, http.HandlerFunc(s.handleGetRun)))
	s.mux.Handle("POST /api/v1/attempts/{id}/cancel", s.requireAuth(true, http.HandlerFunc(s.handleCancelAttempt)))
	s.mux.Handle("POST /api/v1/restore-locations/browse", s.requireAuth(true, http.HandlerFunc(s.handleRestoreBrowse)))
	s.mux.Handle("POST /api/v1/restores", s.requireAuth(true, http.HandlerFunc(s.handleCreateRestore)))
	s.mux.Handle("GET /api/v1/jobs/{id}", s.requireAuth(false, http.HandlerFunc(s.handleGetJob)))
	s.mux.Handle("GET /api/v1/audit", s.requireAuth(false, http.HandlerFunc(s.handleListAudit)))

	// Static SPA fallback
	s.mux.HandleFunc("/", s.handleSPA)
}

func (s *Server) requireAuth(checkCSRF bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rawToken string
		c, cookieErr := r.Cookie(sessionCookieName)
		if cookieErr == nil {
			rawToken = c.Value
		} else if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {
			rawToken = strings.TrimPrefix(authz, "Bearer ")
		}
		sess, err := s.auth.Authenticate(r.Context(), rawToken)
		if err != nil {
			writeErr(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "请先登录管理员账号", "", "", false)
			return
		}
		if checkCSRF && cookieErr == nil {
			csrf := r.Header.Get("X-CSRF-Token")
			if csrf == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(sess.CSRFToken)) != 1 {
				writeErr(w, r, http.StatusForbidden, "CSRF_INVALID", "CSRF 令牌无效或缺失", "", "", false)
				return
			}
		}
		ctx := context.WithValue(r.Context(), ctxSessionKey{}, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": version.Current().Version})
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	initialized, _ := s.auth.IsInitialized(r.Context())
	schemaVer, _ := s.db.SchemaVersion(r.Context())
	paused, pauseReason := s.SystemPauseState(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"version":       version.Current(),
		"initialized":   initialized,
		"schemaVersion": schemaVer,
		"paused":        paused,
		"pauseReason":   pauseReason,
		"vault":     s.vault.Status(),
		"features": map[string]bool{
			"localNode":         true,
			"remoteAgentWss":    true,
			"repoImport":        true,
			"sqliteOnline":      true,
			"maintenanceMode":   s.agentCfg.EnableDocker,
			"flowForm":          true,
			"flowCanvas":        true,
			"branchSchedule":    true,
			"hooks":             true,
			"sseEvents":         true,
			"multiTarget":       true,
			"offlineArchive":    true,
			"recoveryKit":       true,
			"manualMaintenance":   true,
			"selfBackup":        true,
			"webFileTree":       true,
			"singleFileDownload":  true,
			"managedReceivers":  true,
			"patrolAlerts":      true,
			"optInAutoClean":     true,
			"restoreEmptyDir":    true,
			"incrementalArchive":  true,
			"dbTemplates":        true,
			"namedVolumes":       s.agentCfg.EnableDocker,
			"rawFileSync":        true,
			"multiHopTemplates":   true,
			"restrictedSsh":       true,
			"platformAbstraction": true,
			"windowsAgent":        true,
			"macosAgent":          true,
			"optionalE2eeRelay":   true,
		},
	})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		SetupToken      string `json:"setupToken"`
		Login    string `json:"login"`
		Password        string `json:"password"`
		VaultMode       string `json:"vaultMode"` // auto | manual
		VaultPassphrase string `json:"vaultPassphrase"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	switch req.VaultMode {
	case "":
		req.VaultMode = "auto"
	case "auto", "manual":
	default:
		writeErr(w, r, http.StatusUnprocessableEntity, "INVALID_VAULT_MODE", "密钥库模式必须为 auto 或 manual", "vaultMode", "", false)
		return
	}
	if !s.authBudget.acquire(w, r) {
		return
	}
	defer s.authBudget.release()
	initialize := func(ctx context.Context, insertAdmin func(*sql.Tx) error) error {
		return s.vault.InitWith(ctx, req.VaultMode, req.VaultPassphrase, insertAdmin)
	}
	user, err := s.auth.SetupAdminWith(r.Context(), req.SetupToken, req.Login, req.Password, getReqID(r.Context()), initialize)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrAlreadyInitialized):
			writeErr(w, r, http.StatusConflict, "ALREADY_INITIALIZED", "管理员已经初始化过了，不能重复操作", "", "", false)
		case errors.Is(err, auth.ErrInvalidSetupToken):
			writeErr(w, r, http.StatusForbidden, "INVALID_SETUP_TOKEN", "初始化口令不对", "setupToken", "", false)
		case errors.Is(err, auth.ErrSetupTransaction):
			if req.VaultMode == "manual" && len(req.VaultPassphrase) < 8 {
				writeErr(w, r, http.StatusUnprocessableEntity, "VAULT_INIT_FAILED", "解锁口令至少需要 8 个字节", "vaultPassphrase", "", false)
			} else {
				writeErr(w, r, http.StatusInternalServerError, "VAULT_INIT_FAILED", "初始化失败，请检查服务端目录权限和空间后重试", "", "", false)
			}
		default:
			writeErr(w, r, http.StatusUnprocessableEntity, "SETUP_FAILED", err.Error(), "", "", false)
		}
		return
	}

	rawToken, sess, err := s.auth.Login(r.Context(), req.Login, req.Password, getReqID(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusCreated, map[string]any{"user": user, "vault": s.vault.Status()})
		return
	}
	setSessionCookie(w, r, rawToken)
	writeJSON(w, http.StatusCreated, map[string]any{
		"user":      user,
		"csrfToken": sess.CSRFToken,
		"vault":     s.vault.Status(),
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req struct {
		Login    string `json:"login"`
		Password        string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if !s.authBudget.acquire(w, r) {
		return
	}
	defer s.authBudget.release()
	rawToken, sess, err := s.auth.Login(r.Context(), req.Login, req.Password, getReqID(r.Context()))
	if err != nil {
		writeErr(w, r, http.StatusUnauthorized, "INVALID_CREDENTIALS", "账号或密码不对", "", "", false)
		return
	}
	setSessionCookie(w, r, rawToken)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":      map[string]any{"id": sess.UserID, "login": sess.Login},
		"csrfToken": sess.CSRFToken,
		"vault":     s.vault.Status(),
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	_ = s.auth.Logout(r.Context(), sess.TokenHash, sess.UserID, getReqID(r.Context()))
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"status": "logged_out"})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"user":      map[string]any{"id": sess.UserID, "login": sess.Login},
		"csrfToken": sess.CSRFToken,
		"vault":     s.vault.Status(),
	})
}

func (s *Server) handleVaultUnlock(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	sess := getSession(r.Context())
	var req struct {
		Passphrase string `json:"passphrase"`
		MasterKey  string `json:"masterKey"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", "解锁请求格式错误", "", "", false)
		return
	}
	if !s.authBudget.acquire(w, r) {
		return
	}
	defer s.authBudget.release()
	if err := s.vault.Unlock(r.Context(), req.Passphrase, req.MasterKey); err != nil {
		_ = s.db.RecordAudit(r.Context(), sess.UserID, "vault.unlock", "vault", "deny:invalid_key", getReqID(r.Context()))
		writeErr(w, r, http.StatusForbidden, "VAULT_UNLOCK_FAILED", "主密钥或口令不对，密钥库还没解锁", "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "vault.unlock", "vault", "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, s.vault.Status())
}

func (s *Server) handleVaultLock(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	s.vault.Lock()
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "vault.lock", "vault", "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, s.vault.Status())
}

func (s *Server) handleVaultMode(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Mode       string `json:"mode"`
		Passphrase string `json:"passphrase"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if !s.authBudget.acquire(w, r) {
		return
	}
	defer s.authBudget.release()
	if err := s.vault.SwitchMode(r.Context(), req.Mode, req.Passphrase); err != nil {
		code := http.StatusUnprocessableEntity
		if errors.Is(err, vault.ErrVaultLocked) {
			code = http.StatusLocked
		}
		writeErr(w, r, code, "VAULT_MODE_FAILED", err.Error(), "mode", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "vault.mode", req.Mode, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, s.vault.Status())
}

func (s *Server) handleVaultRotate(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Passphrase string `json:"passphrase"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", "轮换请求格式错误", "", "", false)
		return
	}
	if !s.authBudget.acquire(w, r) {
		return
	}
	defer s.authBudget.release()
	if err := s.vault.RotateMasterKey(r.Context(), req.Passphrase); err != nil {
		code := http.StatusUnprocessableEntity
		if errors.Is(err, vault.ErrVaultLocked) {
			code = http.StatusLocked
		}
		writeErr(w, r, code, "VAULT_ROTATE_FAILED", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "vault.rotate", "vault", "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, s.vault.Status())
}

func (s *Server) handleEnableLocalNode(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	id, err := agent.LoadOrCreateIdentity(s.agentCfg.StateDir)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "AGENT_IDENTITY_ERROR", err.Error(), "", "", false)
		return
	}
	caps := agent.ProbeCapabilities(r.Context(), s.agentCfg)
	caps.AllowedRestores = s.agentCfg.LocalRestoreRoots()
	capsBytes, _ := json.Marshal(caps)
	now := store.NowMillis()

	name := s.agentCfg.Name
	if name == "" {
		if h, err := os.Hostname(); err == nil && h != "" {
			name = "本机 (" + h + ")"
		} else {
			name = "本机"
		}
	}

	// Idempotent: repeated calls return the existing local node without creating duplicates.
	var existingID string
	err = s.db.SQL.QueryRowContext(r.Context(), `SELECT id FROM nodes WHERE public_key=? OR is_local=1 LIMIT 1`, id.PublicKey).Scan(&existingID)
	if err == nil {
		_, _ = s.db.SQL.ExecContext(r.Context(), `
			UPDATE nodes SET capabilities_json=?, seen_at=?, revoked_at=NULL WHERE id=?
		`, string(capsBytes), now, existingID)
		node, gerr := s.loadNode(r.Context(), existingID)
		if gerr != nil {
			writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", gerr.Error(), "", "", false)
			return
		}
		writeJSON(w, http.StatusOK, node)
		return
	}

	nodeID := store.NewID("nod")
	_, err = s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO nodes(id, owner_id, name, public_key, generation, capabilities_json, address, seen_at, is_local)
		VALUES(?,?,?,?,1,?,'local',?,1)
	`, nodeID, sess.UserID, name, id.PublicKey, string(capsBytes), now)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}

	// Ensure a default node_local endpoint exists for this local node.
	epID := store.NewID("ep")
	_, _ = s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO endpoints(id, owner_id, name, kind, node_id, config_json)
		VALUES(?,?,?,'node_local',?,?)
	`, epID, sess.UserID, name+" · 本机存储", nodeID, `{"type":"local_fs"}`)

	_ = s.db.RecordAudit(r.Context(), sess.UserID, "node.enable_local", nodeID, "allow", getReqID(r.Context()))
	node, _ := s.loadNode(r.Context(), nodeID)
	writeJSON(w, http.StatusCreated, node)
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, owner_id, name, generation, capabilities_json, COALESCE(address,''), seen_at, revoked_at, is_local
		FROM nodes WHERE owner_id=? ORDER BY is_local DESC, name ASC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	type nodeView struct {
		store.Node
		Online bool `json:"online"`
	}
	items := []nodeView{}
	for rows.Next() {
		var n store.Node
		var caps string
		var seen, revoked sql.NullInt64
		var isLocal int
		if err := rows.Scan(&n.ID, &n.OwnerID, &n.Name, &n.Generation, &caps, &n.Address, &seen, &revoked, &isLocal); err != nil {
			continue
		}
		n.CapabilitiesJSON = s.nodeCapabilities(caps, isLocal == 1)
		n.IsLocal = isLocal == 1
		if seen.Valid {
			v := seen.Int64
			n.SeenAt = &v
		}
		if revoked.Valid {
			v := revoked.Int64
			n.RevokedAt = &v
		}
		online := n.IsLocal || s.gateway.IsOnline(n.ID)
		items = append(items, nodeView{Node: n, Online: online})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	node, err := s.loadNode(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "节点不存在", "", "", false)
		return
	}
	if err := s.auth.AuthorizeResource(r.Context(), sess.UserID, "node.read", node.ID, node.OwnerID, getReqID(r.Context())); err != nil {
		writeErr(w, r, http.StatusForbidden, "FORBIDDEN", "无权访问该节点", "", "", false)
		return
	}
	writeJSON(w, http.StatusOK, node)
}

func (s *Server) loadNode(ctx context.Context, id string) (*store.Node, error) {
	var n store.Node
	var caps string
	var seen, revoked sql.NullInt64
	var isLocal int
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT id, owner_id, name, generation, capabilities_json, COALESCE(address,''), seen_at, revoked_at, is_local
		FROM nodes WHERE id=?
	`, id).Scan(&n.ID, &n.OwnerID, &n.Name, &n.Generation, &caps, &n.Address, &seen, &revoked, &isLocal)
	if err != nil {
		return nil, err
	}
	n.CapabilitiesJSON = s.nodeCapabilities(caps, isLocal == 1)
	n.IsLocal = isLocal == 1
	if seen.Valid {
		v := seen.Int64
		n.SeenAt = &v
	}
	if revoked.Valid {
		v := revoked.Int64
		n.RevokedAt = &v
	}
	return &n, nil
}

// The local panel can install Rclone after device enrollment. Never change a
// remote agent's reported capabilities to match those of the panel.
func (s *Server) nodeCapabilities(raw string, local bool) json.RawMessage {
	if local {
		var caps map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &caps) != nil || caps == nil {
			caps = make(map[string]json.RawMessage)
		}
		var tools map[string]agent.ToolInfo
		if s.restic != nil && json.Unmarshal(caps["tools"], &tools) == nil && tools != nil {
			bin := s.restic.Rclone.Path()
			if old := tools["rclone"]; old.Path != bin || old.Available != (bin != "") {
				tools["rclone"] = agent.ToolInfo{Available: bin != "", Path: bin}
				caps["tools"], _ = json.Marshal(tools)
			}
		}
		caps["allowedSources"], _ = json.Marshal(s.agentCfg.CaptureRoots())
		caps["allowedRepos"], _ = json.Marshal(s.agentCfg.RepositoryRoots())
		caps["allowedRestores"], _ = json.Marshal(s.agentCfg.LocalRestoreRoots())
		if out, err := json.Marshal(caps); err == nil {
			return out
		}
	}
	return json.RawMessage(raw)
}

func (s *Server) handleCreateCredential(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name   string          `json:"name"`
		Kind   string          `json:"kind"`
		Secret string `json:"secret"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Kind == vault.CloudKind {
		writeErr(w, r, 422, "INVALID_KIND", "请从添加仓库接入网盘", "kind", "", false)
		return
	}
	if req.Kind == "" {
		req.Kind = "restic_password"
	}
	if req.Secret == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "EMPTY_SECRET", "密钥内容不能为空", "secret", "", false)
		return
	}
	cred, err := s.vault.CreateCredential(r.Context(), sess.UserID, req.Name, req.Kind, []byte(req.Secret))
	if err != nil {
		if errors.Is(err, vault.ErrVaultLocked) {
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定，请先解锁", "", "", false)
			return
		}
		writeErr(w, r, http.StatusInternalServerError, "VAULT_ERROR", err.Error(), "", "", false)
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "credential.create", cred.ID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusCreated, cred)
}

func (s *Server) handleListCredentials(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, owner_id, name, kind, version, key_version, revoked_at, updated_at
		FROM credentials WHERE owner_id=? AND revoked_at IS NULL ORDER BY updated_at DESC
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []store.Credential{}
	for rows.Next() {
		var c store.Credential
		var rev sql.NullInt64
		if err := rows.Scan(&c.ID, &c.OwnerID, &c.Name, &c.Kind, &c.Version, &c.KeyVersion, &rev, &c.UpdatedAt); err != nil {
			continue
		}
		items = append(items, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleUpdateCredential(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	id := r.PathValue("id")
	var req struct {
		Secret string `json:"secret"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Secret == "" {
		writeErr(w, r, http.StatusUnprocessableEntity, "EMPTY_SECRET", "密钥内容不能为空", "secret", "", false)
		return
	}
	var kind string
	if err := s.db.SQL.QueryRowContext(r.Context(), `SELECT kind FROM credentials WHERE id=? AND owner_id=?`, id, sess.UserID).Scan(&kind); err != nil || kind == vault.CloudKind {
		writeErr(w, r, 404, "NOT_FOUND", "找不到这项密钥或需要从网盘设置更新", "", "", false)
		return
	}
	cred, err := s.vault.UpdateCredential(r.Context(), id, sess.UserID, []byte(req.Secret))
	if err != nil {
		switch {
		case errors.Is(err, vault.ErrVaultLocked):
			writeErr(w, r, http.StatusLocked, "VAULT_LOCKED", "密钥库已锁定", "", "", false)
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "找不到这项密钥", "", "", false)
		default:
			writeErr(w, r, http.StatusInternalServerError, "VAULT_ERROR", err.Error(), "", "", false)
		}
		return
	}
	_ = s.db.RecordAudit(r.Context(), sess.UserID, "credential.update", cred.ID, "allow", getReqID(r.Context()))
	writeJSON(w, http.StatusOK, cred)
}

func (s *Server) handleCreateEndpoint(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	var req struct {
		Name   string          `json:"name"`
		Kind   string          `json:"kind"`
		NodeID *string         `json:"nodeId"`
		Config json.RawMessage `json:"config"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error(), "", "", false)
		return
	}
	if req.Kind == "" {
		req.Kind = "node_local"
	}
	if len(req.Config) == 0 {
		req.Config = json.RawMessage(`{}`)
	}
	epID := store.NewID("ep")
	_, err := s.db.SQL.ExecContext(r.Context(), `
		INSERT INTO endpoints(id, owner_id, name, kind, node_id, config_json) VALUES(?,?,?,?,?,?)
	`, epID, sess.UserID, req.Name, req.Kind, req.NodeID, string(req.Config))
	if err != nil {
		writeErr(w, r, http.StatusUnprocessableEntity, "ENDPOINT_CREATE_FAILED", err.Error(), "", "", false)
		return
	}
	writeJSON(w, http.StatusCreated, store.Endpoint{
		ID: epID, OwnerID: sess.UserID, Name: req.Name, Kind: req.Kind, NodeID: req.NodeID, ConfigJSON: req.Config,
	})
}

func (s *Server) handleListEndpoints(w http.ResponseWriter, r *http.Request) {
	sess := getSession(r.Context())
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT id, owner_id, name, kind, node_id, config_json, probe_json FROM endpoints WHERE owner_id=?
	`, sess.UserID)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []store.Endpoint{}
	for rows.Next() {
		var ep store.Endpoint
		var nodeID, probe sql.NullString
		var cfg string
		if err := rows.Scan(&ep.ID, &ep.OwnerID, &ep.Name, &ep.Kind, &nodeID, &cfg, &probe); err != nil {
			continue
		}
		if nodeID.Valid {
			v := nodeID.String
			ep.NodeID = &v
		}
		ep.ConfigJSON = json.RawMessage(cfg)
		if probe.Valid {
			ep.ProbeJSON = json.RawMessage(probe.String)
		}
		items = append(items, ep)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleListAudit(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if q := r.URL.Query().Get("limit"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT seq, actor, action, resource, decision, request_id, at
		FROM audit ORDER BY seq DESC LIMIT ?
	`, limit)
	if err != nil {
		writeErr(w, r, http.StatusInternalServerError, "DB_ERROR", err.Error(), "", "", false)
		return
	}
	defer rows.Close()
	items := []store.AuditEntry{}
	for rows.Next() {
		var a store.AuditEntry
		if err := rows.Scan(&a.Seq, &a.Actor, &a.Action, &a.Resource, &a.Decision, &a.RequestID, &a.At); err != nil {
			continue
		}
		items = append(items, a)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeErr(w, r, http.StatusNotFound, "NOT_FOUND", "API 路径不存在", "", "", false)
		return
	}
	if s.webFS == nil {
		http.Error(w, "frontend assets unavailable", http.StatusNotFound)
		return
	}
	cleanPath := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if cleanPath == "" || cleanPath == "." {
		cleanPath = "index.html"
	}
	if f, err := s.webFS.Open(cleanPath); err == nil {
		stat, _ := f.Stat()
		_ = f.Close()
		if stat != nil && !stat.IsDir() {
			http.FileServer(http.FS(s.webFS)).ServeHTTP(w, r)
			return
		}
	}
	raw, err := fs.ReadFile(s.webFS, "index.html")
	if err != nil {
		http.Error(w, "index.html missing", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(raw)
}

// checkIdempotency checks request_keys table when Idempotency-Key header is present.
// Returns (cachedStatus, cachedRef, handled, err).
func (s *Server) checkIdempotency(ctx context.Context, actor, route, key string, body []byte) (int, string, bool, error) {
	if strings.TrimSpace(key) == "" {
		return 0, "", false, nil
	}
	sum := sha256.Sum256(body)
	bodyHash := hex.EncodeToString(sum[:])

	var existingHash, resultRef string
	var statusCode int
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT body_hash, status_code, result_ref FROM request_keys WHERE actor=? AND route=? AND key=?
	`, actor, route, key).Scan(&existingHash, &statusCode, &resultRef)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, bodyHash, false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	if existingHash != bodyHash {
		return http.StatusConflict, "", true, store.ErrConflict
	}
	return statusCode, resultRef, true, nil
}

func (s *Server) saveIdempotency(ctx context.Context, actor, route, key, bodyHash string, statusCode int, resultRef string) {
	if strings.TrimSpace(key) == "" {
		return
	}
	_, _ = s.db.SQL.ExecContext(ctx, `
		INSERT OR IGNORE INTO request_keys(actor, route, key, body_hash, status_code, result_ref, created_at)
		VALUES(?,?,?,?,?,?,?)
	`, actor, route, key, bodyHash, statusCode, resultRef, store.NowMillis())
}

func readBodyAndDecode(r *http.Request, dst any) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return raw, nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return raw, err
	}
	return raw, nil
}

func decodeJSON(r *http.Request, dst any) error {
	_, err := readBodyAndDecode(r, dst)
	return err
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func writeErr(w http.ResponseWriter, r *http.Request, status int, code, msg, field, stepID string, retryable bool) {
	writeJSON(w, status, ErrorResponse{
		Code:      code,
		Message:   msg,
		Field:     field,
		StepID:    stepID,
		RequestID: getReqID(r.Context()),
		Retryable: retryable,
	})
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, rawToken string) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  time.Now().Add(auth.SessionTTL),
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) ensureLocalEndpoint(ctx context.Context, ownerID string) (string, error) {
	var epID string
	err := s.db.SQL.QueryRowContext(ctx, `SELECT id FROM endpoints WHERE owner_id=? AND kind='node_local' LIMIT 1`, ownerID).Scan(&epID)
	if err == nil {
		return epID, nil
	}
	var nodeID string
	if err := s.db.SQL.QueryRowContext(ctx, `SELECT id FROM nodes WHERE owner_id=? AND is_local=1 LIMIT 1`, ownerID).Scan(&nodeID); err != nil {
		return "", errors.New("请先启用本机")
	}
	epID = store.NewID("ep")
	_, err = s.db.SQL.ExecContext(ctx, `
		INSERT INTO endpoints(id, owner_id, name, kind, node_id, config_json) VALUES(?,?,'本机存储','node_local',?,'{"type":"local_fs"}')
	`, epID, ownerID, nodeID)
	return epID, err
}

func fmtETag(rev int) string {
	return fmt.Sprintf(`"v%d"`, rev)
}
