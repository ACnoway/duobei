package receiver

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

var (
	ErrMountLost = errors.New("receiver storage mount sentinel missing: refusing to write to unmounted/empty directory")
)

type ManagedReceiver struct {
	ID               string  `json:"id"`
	OwnerID          string  `json:"ownerId"`
	NodeID           *string `json:"nodeId,omitempty"`
	Name             string  `json:"name"`
	ListenAddr       string  `json:"listenAddr"`
	DataDir          string  `json:"dataDir"`
	SentinelFile     string  `json:"sentinelFile"`
	AppendOnly       bool    `json:"appendOnly"`
	CredVersion      int     `json:"credVersion"`
	State            string  `json:"state"`
	LastMountCheckAt *int64  `json:"lastMountCheckAt,omitempty"`
	LastMountOK      bool    `json:"lastMountOk"`
	CreatedAt        int64   `json:"createdAt"`
}

type RotatedCredentials struct {
	ReceiverID  string `json:"receiverId"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	CredVersion int    `json:"credVersion"`
}

// Create initializes a managed append-only rest-server data directory with mount sentinel protection
// and initial bcrypt .htpasswd credentials stored in Vault.
func Create(ctx context.Context, db *store.DB, v *vault.Vault, ownerID string, nodeID *string, name, listenAddr, dataDir string, appendOnly bool, reqID string) (*ManagedReceiver, *RotatedCredentials, error) {
	if !v.IsUnlocked() {
		return nil, nil, vault.ErrVaultLocked
	}
	if strings.TrimSpace(dataDir) == "" {
		return nil, nil, errors.New("dataDir is required")
	}
	if listenAddr == "" {
		listenAddr = ":8443"
	}
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		return nil, nil, err
	}

	id := store.NewID("rcv")
	sentinelPath := filepath.Join(dataDir, ".duobei-mount-sentinel")
	f, err := os.OpenFile(sentinelPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, err
	}
	_, writeErr := f.WriteString("duobei-receiver:" + id + "\n")
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return nil, nil, fmt.Errorf("write mount sentinel: %w", err)
	}

	user := "duobei_" + id[len(id)-6:]
	pass := randomSecret(20)
	if err := writeHtpasswd(filepath.Join(dataDir, ".htpasswd"), user, pass); err != nil {
		return nil, nil, err
	}

	secretJSON, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	cred, err := v.CreateCredential(ctx, ownerID, "receiver:"+name, "rest_server_htpasswd", secretJSON)
	if err != nil {
		return nil, nil, err
	}

	now := store.NowMillis()
	ao := 0
	if appendOnly {
		ao = 1
	}
	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO managed_receivers(id, owner_id, node_id, name, listen_addr, data_dir, sentinel_file, append_only, cred_version, htpasswd_ref, state, last_mount_check_at, last_mount_ok, created_at)
		VALUES(?,?,?,?,?,?,?,?,1,?,'active',?,1,?)
	`, id, ownerID, nodeID, name, listenAddr, dataDir, sentinelPath, ao, cred.ID, now, now)
	if err != nil {
		return nil, nil, err
	}
	_ = db.RecordAudit(ctx, ownerID, "receiver.create", id, "allow", reqID)

	rec := &ManagedReceiver{
		ID: id, OwnerID: ownerID, NodeID: nodeID, Name: name, ListenAddr: listenAddr,
		DataDir: dataDir, SentinelFile: sentinelPath, AppendOnly: appendOnly, CredVersion: 1,
		State: "active", LastMountCheckAt: &now, LastMountOK: true, CreatedAt: now,
	}
	return rec, &RotatedCredentials{ReceiverID: id, Username: user, Password: pass, CredVersion: 1}, nil
}

// RotateCredentials replaces the .htpasswd file atomically so previous credentials immediately stop working.
func RotateCredentials(ctx context.Context, db *store.DB, v *vault.Vault, receiverID, actor, reqID string) (*RotatedCredentials, error) {
	if !v.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	var ownerID, dataDir, sentinel string
	var htRef sql.NullString
	var credVer int
	err := db.SQL.QueryRowContext(ctx, `
		SELECT owner_id, data_dir, sentinel_file, htpasswd_ref, cred_version FROM managed_receivers WHERE id=? AND owner_id=?
	`, receiverID, actor).Scan(&ownerID, &dataDir, &sentinel, &htRef, &credVer)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := verifySentinel(sentinel, receiverID); err != nil {
		return nil, err
	}

	user := "duobei_" + receiverID[len(receiverID)-6:]
	newPass := randomSecret(20)
	if err := writeHtpasswd(filepath.Join(dataDir, ".htpasswd"), user, newPass); err != nil {
		return nil, err
	}
	secretJSON, _ := json.Marshal(map[string]string{"username": user, "password": newPass})
	if htRef.Valid {
		if _, err := v.UpdateCredential(ctx, htRef.String, ownerID, secretJSON); err != nil {
			return nil, err
		}
	}
	newVer := credVer + 1
	_, err = db.SQL.ExecContext(ctx, `UPDATE managed_receivers SET cred_version=? WHERE id=?`, newVer, receiverID)
	if err != nil {
		return nil, err
	}
	_ = db.RecordAudit(ctx, actor, "receiver.rotate_credentials", receiverID, "allow", reqID)
	return &RotatedCredentials{ReceiverID: receiverID, Username: user, Password: newPass, CredVersion: newVer}, nil
}

// CheckMountHealth verifies the receiver directory still contains its expected mount sentinel file.
// Prevents writing into an unmounted / empty mountpoint when a NAS or external disk disconnects.
func CheckMountHealth(ctx context.Context, db *store.DB, receiverID string) (bool, error) {
	var dataDir, sentinel string
	if err := db.SQL.QueryRowContext(ctx, `SELECT data_dir, sentinel_file FROM managed_receivers WHERE id=?`, receiverID).Scan(&dataDir, &sentinel); err != nil {
		return false, err
	}
	now := store.NowMillis()
	err := verifySentinel(sentinel, receiverID)
	if err != nil {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE managed_receivers SET last_mount_check_at=?, last_mount_ok=0, state='mount_lost' WHERE id=?`, now, receiverID)
		return false, err
	}
	_, _ = db.SQL.ExecContext(ctx, `UPDATE managed_receivers SET last_mount_check_at=?, last_mount_ok=1, state='active' WHERE id=?`, now, receiverID)
	return true, nil
}

// VerifyHtpasswd checks whether username/password matches the current .htpasswd file (used in tests & auth).
func VerifyHtpasswd(htpasswdPath, username, password string) bool {
	raw, err := os.ReadFile(htpasswdPath)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 && parts[0] == username {
			return bcrypt.CompareHashAndPassword([]byte(parts[1]), []byte(password)) == nil
		}
	}
	return false
}

func verifySentinel(sentinelPath, receiverID string) error {
	info, err := os.Lstat(sentinelPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 256 {
		return ErrMountLost
	}
	raw, err := os.ReadFile(sentinelPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMountLost, err)
	}
	expected := "duobei-receiver:" + receiverID
	if strings.TrimSpace(string(raw)) != expected {
		return fmt.Errorf("%w: sentinel mismatch", ErrMountLost)
	}
	return nil
}

func writeHtpasswd(path, username, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".htpasswd-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(username + ":" + string(hash) + "\n")
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func randomSecret(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
