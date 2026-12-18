package relay

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/crypto/hkdf"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/outbound"
	"github.com/ACnoway/duobei/internal/store"
)

var (
	ErrRelayNotAuthorized = errors.New("relay route is not explicitly enabled by user")
	ErrDirectPathHealthy  = errors.New("direct connection to target succeeded; relay is only allowed when direct path fails")
	ErrRelayQuotaExceeded = errors.New("relay traffic quota exceeded")
	ErrRelaySessionClosed = errors.New("relay session is closed, expired, or revoked")
	ErrRelayDeviceRevoked = errors.New("source or target device is revoked")
	ErrRelayTokenInvalid  = errors.New("invalid relay session token")
)

type DirectDiagnosis struct {
	Denied     bool   `json:"denied,omitempty"`
	TargetAddr string `json:"targetAddr"`
	Reachable  bool   `json:"reachable"`
	LatencyMs  int64  `json:"latencyMs"`
	Error      string `json:"error,omitempty"`
	ProbedAt   int64  `json:"probedAt"`
}

type Route struct {
	ID                  string `json:"id"`
	OwnerID             string `json:"ownerId"`
	Name                string `json:"name"`
	SourceNodeID        string `json:"sourceNodeId"`
	TargetNodeID        string `json:"targetNodeId"`
	TargetAddr          string `json:"targetAddr"`
	Enabled             bool   `json:"enabled"`
	OnlyOnDirectFailure bool   `json:"onlyOnDirectFailure"`
	QuotaBytes          int64  `json:"quotaBytes"`
	UsedBytes           int64  `json:"usedBytes"`
	MaxSessionTTLSec    int    `json:"maxSessionTtlSec"`
	LastDirectProbeOK   *bool  `json:"lastDirectProbeOk,omitempty"`
	LastDirectProbeAt   *int64 `json:"lastDirectProbeAt,omitempty"`
	LastDirectError     string `json:"lastDirectError,omitempty"`
	CreatedAt           int64  `json:"createdAt"`
}

type Session struct {
	ID               string `json:"id"`
	RouteID          string `json:"routeId"`
	SourceNodeID     string `json:"sourceNodeId"`
	TargetNodeID     string `json:"targetNodeId"`
	TargetAddr       string `json:"targetAddr"`
	SessionToken     string `json:"sessionToken,omitempty"` // returned once on creation
	E2EECipher       string `json:"e2eeCipher"`
	QuotaBytes       int64  `json:"quotaBytes"`
	BytesTransferred int64  `json:"bytesTransferred"`
	State            string `json:"state"`
	StoredAsReplica  bool   `json:"storedAsReplica"` // Always false: relay NEVER stores backup replicas!
	ExpiresAt        int64  `json:"expiresAt"`
	CreatedAt        int64  `json:"createdAt"`
}

type ForwardResult struct {
	SessionID        string `json:"sessionId"`
	Seq              int    `json:"seq"`
	ForwardedBytes   int64  `json:"forwardedBytes"`
	TotalSessionUsed int64  `json:"totalSessionUsed"`
	RemainingQuota   int64  `json:"remainingQuota"`
	OpaqueCiphertext string `json:"opaqueCiphertext"` // Relay only forwards opaque E2EE ciphertext
	StoredAsReplica  bool   `json:"storedAsReplica"`  // Always false
}

// DiagnoseDirectPath tests TCP reachability directly to targetAddr before allowing relay fallback.
func DiagnoseDirectPath(ctx context.Context, targetAddr string, timeout time.Duration) DirectDiagnosis {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := outbound.DialContext(ctx, "tcp", strings.TrimSpace(targetAddr))
	lat := time.Since(start).Milliseconds()
	now := store.NowMillis()
	if err != nil {
		return DirectDiagnosis{
			Denied:     errors.Is(err, outbound.ErrDenied),
			TargetAddr: targetAddr,
			Reachable:  false,
			LatencyMs:  lat,
			Error:      "direct connection failed or denied",
			ProbedAt:   now,
		}
	}
	_ = conn.Close()
	return DirectDiagnosis{
		TargetAddr: targetAddr,
		Reachable:  true,
		LatencyMs:  lat,
		ProbedAt:   now,
	}
}

// OpenSession opens a short-lived, quota-bounded, E2EE data relay session strictly when:
// - Route is explicitly enabled by user
// - Neither source nor target node is revoked
// - If only_on_direct_failure=1, direct path probe MUST fail (relay is forbidden when direct succeeds!)
// - Traffic quota has remaining headroom
func OpenSession(ctx context.Context, db *store.DB, ownerID, routeID string, ttlSeconds int, reqQuotaBytes int64) (*Session, *DirectDiagnosis, error) {
	var (
		r            Route
		en, onlyFail int
		lastOK       sql.NullInt64
		lastAt       sql.NullInt64
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT id, owner_id, name, source_node_id, target_node_id, target_addr, enabled,
		       only_on_direct_failure, quota_bytes, used_bytes, max_session_ttl_sec,
		       last_direct_probe_ok, last_direct_probe_at, last_direct_error, created_at
		FROM relay_routes r WHERE id=? AND owner_id=?
		AND EXISTS (SELECT 1 FROM nodes n WHERE n.id=r.source_node_id AND n.owner_id=r.owner_id)
		AND EXISTS (SELECT 1 FROM nodes n WHERE n.id=r.target_node_id AND n.owner_id=r.owner_id)
	`, routeID, ownerID).Scan(
		&r.ID, &r.OwnerID, &r.Name, &r.SourceNodeID, &r.TargetNodeID, &r.TargetAddr, &en,
		&onlyFail, &r.QuotaBytes, &r.UsedBytes, &r.MaxSessionTTLSec,
		&lastOK, &lastAt, &r.LastDirectError, &r.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, store.ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	r.Enabled = en == 1
	r.OnlyOnDirectFailure = onlyFail == 1

	if !r.Enabled {
		return nil, nil, ErrRelayNotAuthorized
	}

	// Verify neither endpoint node is revoked
	if revoked, err := isAnyNodeRevoked(ctx, db, r.SourceNodeID, r.TargetNodeID); err != nil {
		return nil, nil, err
	} else if revoked {
		return nil, nil, ErrRelayDeviceRevoked
	}

	// Direct-path pre-check: refuse relay when direct path is reachable!
	diag := DiagnoseDirectPath(ctx, r.TargetAddr, 1500*time.Millisecond)
	if diag.Denied {
		return nil, &diag, outbound.ErrDenied
	}
	okInt := 0
	if diag.Reachable {
		okInt = 1
	}
	_, _ = db.SQL.ExecContext(ctx, `
		UPDATE relay_routes SET last_direct_probe_ok=?, last_direct_probe_at=?, last_direct_error=? WHERE id=? AND owner_id=?
	`, okInt, diag.ProbedAt, diag.Error, r.ID, ownerID)

	if r.OnlyOnDirectFailure && diag.Reachable {
		return nil, &diag, ErrDirectPathHealthy
	}

	remaining := r.QuotaBytes - r.UsedBytes
	if remaining <= 0 {
		return nil, &diag, ErrRelayQuotaExceeded
	}
	sessQuota := remaining
	if reqQuotaBytes > 0 && reqQuotaBytes < sessQuota {
		sessQuota = reqQuotaBytes
	}

	if ttlSeconds <= 0 || ttlSeconds > r.MaxSessionTTLSec {
		ttlSeconds = r.MaxSessionTTLSec
	}

	rawTokBytes := make([]byte, 24)
	if _, err := rand.Read(rawTokBytes); err != nil {
		return nil, &diag, err
	}
	rawTok := "rly_" + hex.EncodeToString(rawTokBytes)
	tokHash := auth.HashToken(rawTok)

	now := store.NowMillis()
	expiresAt := now + int64(ttlSeconds)*1000
	sessID := store.NewID("rls")

	if _, err := db.SQL.ExecContext(ctx, `
		INSERT INTO relay_sessions(
			id, route_id, owner_id, source_node_id, target_node_id, target_addr,
			token_hash, e2ee_cipher, quota_bytes, bytes_transferred, state, expires_at, created_at
		) VALUES(?, ?, ?, ?, ?, ?, ?, 'x25519-aes256gcm', ?, 0, 'active', ?, ?)
	`, sessID, r.ID, ownerID, r.SourceNodeID, r.TargetNodeID, r.TargetAddr, tokHash, sessQuota, expiresAt, now); err != nil {
		return nil, &diag, err
	}

	return &Session{
		ID:               sessID,
		RouteID:          r.ID,
		SourceNodeID:     r.SourceNodeID,
		TargetNodeID:     r.TargetNodeID,
		TargetAddr:       r.TargetAddr,
		SessionToken:     rawTok,
		E2EECipher:       "x25519-aes256gcm",
		QuotaBytes:       sessQuota,
		BytesTransferred: 0,
		State:            "active",
		StoredAsReplica:  false,
		ExpiresAt:        expiresAt,
		CreatedAt:        now,
	}, &diag, nil
}

// ForwardFrame accounts and forwards an opaque E2EE ciphertext frame through an active relay session.
// The gateway NEVER decrypts payload or holds repository credentials, and NEVER stores it as a replica.
func ForwardFrame(ctx context.Context, db *store.DB, ownerID, sessionID, sessionToken string, seq int, ciphertextB64 string) (*ForwardResult, error) {
	cipherBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(ciphertextB64))
	if err != nil || len(cipherBytes) == 0 {
		return nil, errors.New("ciphertext must be non-empty base64")
	}
	frameLen := int64(len(cipherBytes))
	now := store.NowMillis()

	var (
		routeID, srcID, dstID, tokHash, state string
		sessQuota, sessUsed, expiresAt        int64
		routeQuota, routeUsed                 int64
		routeEnabled                          int
	)
	err = db.SQL.QueryRowContext(ctx, `
		SELECT s.route_id, s.source_node_id, s.target_node_id, s.token_hash, s.state,
		       s.quota_bytes, s.bytes_transferred, s.expires_at,
		       r.quota_bytes, r.used_bytes, r.enabled
		FROM relay_sessions s
		JOIN relay_routes r ON r.id=s.route_id AND r.owner_id=s.owner_id AND r.source_node_id=s.source_node_id AND r.target_node_id=s.target_node_id
		JOIN nodes a ON a.id=s.source_node_id AND a.owner_id=s.owner_id
		JOIN nodes b ON b.id=s.target_node_id AND b.owner_id=s.owner_id
		WHERE s.id=? AND s.owner_id=?
	`, sessionID, ownerID).Scan(
		&routeID, &srcID, &dstID, &tokHash, &state,
		&sessQuota, &sessUsed, &expiresAt,
		&routeQuota, &routeUsed, &routeEnabled,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(auth.HashToken(sessionToken)), []byte(tokHash)) != 1 {
		return nil, ErrRelayTokenInvalid
	}
	if state != "active" || routeEnabled == 0 {
		return nil, ErrRelaySessionClosed
	}
	if now > expiresAt {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE relay_sessions SET state='expired', closed_at=? WHERE id=? AND owner_id=? AND state='active'`, now, sessionID, ownerID)
		return nil, ErrRelaySessionClosed
	}
	if revoked, err := isAnyNodeRevoked(ctx, db, srcID, dstID); err != nil {
		return nil, err
	} else if revoked {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE relay_sessions SET state='revoked', closed_at=? WHERE id=? AND owner_id=? AND state='active'`, now, sessionID, ownerID)
		return nil, ErrRelayDeviceRevoked
	}

	// Enforce hard traffic quota BEFORE forwarding bytes
	if frameLen > sessQuota-sessUsed || frameLen > routeQuota-routeUsed {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE relay_sessions SET state='quota_exceeded', closed_at=? WHERE id=? AND owner_id=? AND state='active'`, now, sessionID, ownerID)
		return nil, ErrRelayQuotaExceeded
	}

	newSessUsed := sessUsed + frameLen
	newRouteUsed := routeUsed + frameLen
	if err := db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE relay_sessions SET bytes_transferred=? WHERE id=? AND owner_id=? AND state='active' AND bytes_transferred=? AND expires_at>?`, newSessUsed, sessionID, ownerID, sessUsed, store.NowMillis())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrRelaySessionClosed
		}
		res, err = tx.ExecContext(ctx, `UPDATE relay_routes SET used_bytes=? WHERE id=? AND owner_id=? AND enabled=1 AND used_bytes=? AND quota_bytes>=?`, newRouteUsed, routeID, ownerID, routeUsed, newRouteUsed)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrRelaySessionClosed
		}
		return nil
	}); err != nil {
		return nil, err
	}

	rem := sessQuota - newSessUsed
	if routeQuota-newRouteUsed < rem {
		rem = routeQuota - newRouteUsed
	}
	return &ForwardResult{
		SessionID:        sessionID,
		Seq:              seq,
		ForwardedBytes:   frameLen,
		TotalSessionUsed: newSessUsed,
		RemainingQuota:   rem,
		OpaqueCiphertext: ciphertextB64,
		StoredAsReplica:  false,
	}, nil
}

// CloseSession transitions an active session to 'completed' or 'interrupted'.
// On interruption, only this hop needs retry — upstream completed replicas remain untouched.
func CloseSession(ctx context.Context, db *store.DB, ownerID, sessionID, targetState string) error {
	if targetState != "completed" && targetState != "interrupted" && targetState != "revoked" {
		return fmt.Errorf("invalid close state %q", targetState)
	}
	res, err := db.SQL.ExecContext(ctx, `
		UPDATE relay_sessions SET state=?, closed_at=? WHERE id=? AND owner_id=? AND state='active'
		AND EXISTS (SELECT 1 FROM relay_routes r WHERE r.id=relay_sessions.route_id AND r.owner_id=relay_sessions.owner_id)
	`, targetState, store.NowMillis(), sessionID, ownerID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return store.ErrNotFound
	}
	return nil
}

// RevokeNodeSessions immediately terminates all active relay sessions involving a revoked node.
func RevokeNodeSessions(ctx context.Context, db *store.DB, nodeID string) (int64, error) {
	res, err := db.SQL.ExecContext(ctx, `
		UPDATE relay_sessions SET state='revoked', closed_at=?
		WHERE state='active' AND (source_node_id=? OR target_node_id=?)
	`, store.NowMillis(), nodeID, nodeID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func isAnyNodeRevoked(ctx context.Context, db *store.DB, nodeA, nodeB string) (bool, error) {
	var cnt int
	err := db.SQL.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM nodes WHERE id IN (?, ?) AND revoked_at IS NOT NULL
	`, nodeA, nodeB).Scan(&cnt)
	return cnt > 0, err
}

// --- End-to-End X25519 + AES-256-GCM Framing (Endpoints Only; Gateway Never Sees Keys/Plaintext) ---

func GenerateE2EEKeypair() (*ecdh.PrivateKey, error) {
	return ecdh.X25519().GenerateKey(rand.Reader)
}

func DeriveSessionAEADKey(myPriv *ecdh.PrivateKey, peerPub *ecdh.PublicKey, sessionID string) ([]byte, error) {
	shared, err := myPriv.ECDH(peerPub)
	if err != nil {
		return nil, err
	}
	r := hkdf.New(sha256.New, shared, []byte("duobei-relay-e2ee-v1"), []byte(sessionID))
	key := make([]byte, 32)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, err
	}
	return key, nil
}

func SealE2EEFrame(key []byte, sessionID string, seq uint64, plaintext []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := frameAAD(sessionID, seq)
	ct := gcm.Seal(nil, nonce, plaintext, aad)
	return append(nonce, ct...), nil
}

func OpenE2EEFrame(key []byte, sessionID string, seq uint64, frame []byte) ([]byte, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(frame) <= ns {
		return nil, errors.New("ciphertext frame too short")
	}
	return gcm.Open(nil, frame[:ns], frame[ns:], frameAAD(sessionID, seq))
}

func frameAAD(sessionID string, seq uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], seq)
	return append([]byte("duobei-e2ee:"+sessionID+":"), b[:]...)
}
