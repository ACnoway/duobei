package vault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"

	"github.com/ACnoway/duobei/internal/store"
)

var (
	ErrVaultLocked      = errors.New("vault is locked")
	ErrVaultNotInit     = errors.New("vault is not initialized")
	ErrInvalidMasterKey = errors.New("invalid master key or passphrase")
)

const verifyPlaintext = "duobei-vault-canary-v1"

type KDFParams struct {
	Algorithm string `json:"algorithm"`
	Time      uint32 `json:"time"`
	Memory    uint32 `json:"memory"`
	Threads   uint8  `json:"threads"`
	SaltB64   string `json:"salt"`
}

type Status struct {
	Initialized      bool   `json:"initialized"`
	Mode             string `json:"mode"`
	Locked           bool   `json:"locked"`
	KeyID            string `json:"keyId,omitempty"`
	ActiveKeyVersion int    `json:"activeKeyVersion"`
	Reason           string `json:"reason,omitempty"`
}

type Vault struct {
	db          *store.DB
	keyFilePath string

	mu               sync.RWMutex
	initialized      bool
	mode             string
	keyID            string
	activeKeyVersion int
	masterKey        []byte
	lockReason       string
}

func New(db *store.DB, keyFilePath string) *Vault {
	return &Vault{
		db:          db,
		keyFilePath: keyFilePath,
		mode:        "auto",
	}
}

// LoadAndTryUnlock reads vault metadata from DB and attempts auto-unlock when mode is "auto".
// If the key file is missing or wrong, the vault stays locked and never regenerates a replacement key.
func (v *Vault) LoadAndTryUnlock(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	var (
		mode             string
		activeKeyVersion int
		keyID            string
		kdfJSON          sql.NullString
		wrappedMaster    []byte
		verifyNonce      []byte
		verifyCipher     []byte
	)
	err := v.db.SQL.QueryRowContext(ctx, `
		SELECT mode, active_key_version, key_id, kdf_params_json, wrapped_master_key, verify_nonce, verify_ciphertext
		FROM vault_meta WHERE id = 1
	`).Scan(&mode, &activeKeyVersion, &keyID, &kdfJSON, &wrappedMaster, &verifyNonce, &verifyCipher)
	if errors.Is(err, sql.ErrNoRows) {
		v.initialized = false
		v.masterKey = nil
		v.lockReason = "vault not initialized"
		return nil
	}
	if err != nil {
		return fmt.Errorf("load vault_meta: %w", err)
	}

	v.initialized = true
	v.mode = mode
	v.activeKeyVersion = activeKeyVersion
	v.keyID = keyID
	v.masterKey = nil

	if mode == "manual" {
		v.lockReason = "manual unlock required"
		return nil
	}

	rawKey, err := readKeyFile(v.keyFilePath)
	if err != nil {
		v.lockReason = fmt.Sprintf("master key file unavailable: %v", err)
		return nil
	}
	if err := verifyMasterKey(rawKey, keyID, activeKeyVersion, verifyNonce, verifyCipher); err != nil {
		v.lockReason = "master key verification failed"
		return nil
	}
	v.masterKey = rawKey
	v.lockReason = ""
	return nil
}

// InitAuto creates a new random master key, saves it to keyFilePath (0600), and persists vault_meta.
// If keyFilePath already exists with a valid 32-byte key, it uses that key.
func (v *Vault) InitAuto(ctx context.Context) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.initialized {
		return nil
	}
	var existing int
	if err := v.db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM vault_meta WHERE id=1`).Scan(&existing); err != nil {
		return err
	}
	if existing > 0 {
		return errors.New("vault already initialized")
	}

	mk, err := readKeyFile(v.keyFilePath)
	if err != nil {
		mk = make([]byte, 32)
		if _, err := rand.Read(mk); err != nil {
			return err
		}
		if err := writeKeyFile(v.keyFilePath, mk); err != nil {
			return fmt.Errorf("write master key file: %w", err)
		}
	}

	keyID := keyFingerprint(mk)
	nonce, ct, err := sealCanary(mk, keyID, 1)
	if err != nil {
		return err
	}
	_, err = v.db.SQL.ExecContext(ctx, `
		INSERT INTO vault_meta(id, mode, active_key_version, key_id, kdf_params_json, wrapped_master_key, verify_nonce, verify_ciphertext, updated_at)
		VALUES(1, 'auto', 1, ?, NULL, NULL, ?, ?, ?)
	`, keyID, nonce, ct, store.NowMillis())
	if err != nil {
		return err
	}
	v.initialized = true
	v.mode = "auto"
	v.activeKeyVersion = 1
	v.keyID = keyID
	v.masterKey = mk
	v.lockReason = ""
	return nil
}

// InitManual initializes the vault in manual unlock mode using an Argon2id-wrapped master key.
func (v *Vault) InitManual(ctx context.Context, passphrase string) error {
	if len(passphrase) < 8 {
		return errors.New("vault passphrase must be at least 8 characters")
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	var existing int
	if err := v.db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM vault_meta WHERE id=1`).Scan(&existing); err != nil {
		return err
	}
	if existing > 0 {
		return errors.New("vault already initialized")
	}

	mk := make([]byte, 32)
	if _, err := rand.Read(mk); err != nil {
		return err
	}
	params, wrapped, err := wrapWithPassphrase(mk, passphrase)
	if err != nil {
		return err
	}
	kdfBytes, err := json.Marshal(params)
	if err != nil {
		return err
	}
	keyID := keyFingerprint(mk)
	nonce, ct, err := sealCanary(mk, keyID, 1)
	if err != nil {
		return err
	}

	_, err = v.db.SQL.ExecContext(ctx, `
		INSERT INTO vault_meta(id, mode, active_key_version, key_id, kdf_params_json, wrapped_master_key, verify_nonce, verify_ciphertext, updated_at)
		VALUES(1, 'manual', 1, ?, ?, ?, ?, ?, ?)
	`, keyID, string(kdfBytes), wrapped, nonce, ct, store.NowMillis())
	if err != nil {
		return err
	}
	v.initialized = true
	v.mode = "manual"
	v.activeKeyVersion = 1
	v.keyID = keyID
	v.masterKey = mk
	v.lockReason = ""
	return nil
}

// Unlock unlocks the vault using a passphrase (manual mode) or raw hex/base64 master key / re-reading keyFile (auto mode).
func (v *Vault) Unlock(ctx context.Context, passphrase string, rawKeyHex string) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	var (
		mode             string
		activeKeyVersion int
		keyID            string
		kdfJSON          sql.NullString
		wrappedMaster    []byte
		verifyNonce      []byte
		verifyCipher     []byte
	)
	err := v.db.SQL.QueryRowContext(ctx, `
		SELECT mode, active_key_version, key_id, kdf_params_json, wrapped_master_key, verify_nonce, verify_ciphertext
		FROM vault_meta WHERE id = 1
	`).Scan(&mode, &activeKeyVersion, &keyID, &kdfJSON, &wrappedMaster, &verifyNonce, &verifyCipher)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrVaultNotInit
	}
	if err != nil {
		return err
	}

	var mk []byte
	if mode == "manual" {
		if passphrase == "" {
			return ErrInvalidMasterKey
		}
		var params KDFParams
		if err := json.Unmarshal([]byte(kdfJSON.String), &params); err != nil {
			return fmt.Errorf("invalid kdf params: %w", err)
		}
		mk, err = unwrapWithPassphrase(wrappedMaster, passphrase, params)
		if err != nil {
			return ErrInvalidMasterKey
		}
	} else {
		if rawKeyHex != "" {
			mk, err = parseKeyMaterial(rawKeyHex)
			if err != nil {
				return ErrInvalidMasterKey
			}
		} else {
			mk, err = readKeyFile(v.keyFilePath)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrInvalidMasterKey, err)
			}
		}
	}

	if err := verifyMasterKey(mk, keyID, activeKeyVersion, verifyNonce, verifyCipher); err != nil {
		return ErrInvalidMasterKey
	}

	v.initialized = true
	v.mode = mode
	v.activeKeyVersion = activeKeyVersion
	v.keyID = keyID
	v.masterKey = mk
	v.lockReason = ""
	return nil
}

// Lock wipes the in-memory master key and marks the vault locked.
func (v *Vault) Lock() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for i := range v.masterKey {
		v.masterKey[i] = 0
	}
	v.masterKey = nil
	v.lockReason = "locked by operator"
}

func (v *Vault) Status() Status {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return Status{
		Initialized:      v.initialized,
		Mode:             v.mode,
		Locked:           !v.initialized || len(v.masterKey) == 0,
		KeyID:            v.keyID,
		ActiveKeyVersion: v.activeKeyVersion,
		Reason:           v.lockReason,
	}
}

func (v *Vault) IsUnlocked() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.initialized && len(v.masterKey) == 32
}

// SwitchMode toggles between auto and manual unlock modes after verifying the current vault is unlocked.
func (v *Vault) SwitchMode(ctx context.Context, newMode string, passphrase string) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if !v.initialized || len(v.masterKey) != 32 {
		return ErrVaultLocked
	}
	switch newMode {
	case "manual":
		if len(passphrase) < 8 {
			return errors.New("passphrase must be at least 8 characters")
		}
		params, wrapped, err := wrapWithPassphrase(v.masterKey, passphrase)
		if err != nil {
			return err
		}
		// Verify unwrap before persisting
		checkMK, err := unwrapWithPassphrase(wrapped, passphrase, params)
		if err != nil || keyFingerprint(checkMK) != v.keyID {
			return errors.New("passphrase verification failed")
		}
		kdfBytes, _ := json.Marshal(params)
		_, err = v.db.SQL.ExecContext(ctx, `
			UPDATE vault_meta SET mode='manual', kdf_params_json=?, wrapped_master_key=?, updated_at=? WHERE id=1
		`, string(kdfBytes), wrapped, store.NowMillis())
		if err != nil {
			return err
		}
		v.mode = "manual"
		return nil
	case "auto":
		if err := writeKeyFile(v.keyFilePath, v.masterKey); err != nil {
			return fmt.Errorf("write key file: %w", err)
		}
		checkMK, err := readKeyFile(v.keyFilePath)
		if err != nil || keyFingerprint(checkMK) != v.keyID {
			return errors.New("failed to verify written key file")
		}
		_, err = v.db.SQL.ExecContext(ctx, `
			UPDATE vault_meta SET mode='auto', kdf_params_json=NULL, wrapped_master_key=NULL, updated_at=? WHERE id=1
		`, store.NowMillis())
		if err != nil {
			return err
		}
		v.mode = "auto"
		return nil
	default:
		return fmt.Errorf("unsupported vault mode %q", newMode)
	}
}

// RotateMasterKey generates a new master key, re-wraps all stored credential DEKs atomically, and updates key material.
func (v *Vault) RotateMasterKey(ctx context.Context, passphrase string) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if !v.initialized || len(v.masterKey) != 32 {
		return ErrVaultLocked
	}
	oldMK := v.masterKey
	newMK := make([]byte, 32)
	if _, err := rand.Read(newMK); err != nil {
		return err
	}
	newKeyVer := v.activeKeyVersion + 1
	newKeyID := keyFingerprint(newMK)

	var kdfJSON sql.NullString
	var wrappedMaster []byte
	if v.mode == "manual" {
		if len(passphrase) < 8 {
			return errors.New("manual mode requires passphrase (min 8 chars) for rotation")
		}
		params, wrapped, err := wrapWithPassphrase(newMK, passphrase)
		if err != nil {
			return err
		}
		b, _ := json.Marshal(params)
		kdfJSON = sql.NullString{String: string(b), Valid: true}
		wrappedMaster = wrapped
	}

	nonce, ct, err := sealCanary(newMK, newKeyID, newKeyVer)
	if err != nil {
		return err
	}

	err = v.db.WithTx(ctx, func(tx *sql.Tx) error {
		type credRow struct {
			id      string
			ver     int
			keyVer  int
			wrapped []byte
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, version, key_version, wrapped_key FROM credentials`)
		if err != nil {
			return err
		}
		var creds []credRow
		for rows.Next() {
			var r credRow
			if err := rows.Scan(&r.id, &r.ver, &r.keyVer, &r.wrapped); err != nil {
				_ = rows.Close()
				return err
			}
			creds = append(creds, r)
		}
		_ = rows.Close()

		for _, r := range creds {
			dek, err := openWithAAD(oldMK, r.wrapped, dekAAD(r.id, r.ver, r.keyVer))
			if err != nil {
				return fmt.Errorf("unwrap dek for %s: %w", r.id, err)
			}
			reWrapped, err := sealWithAAD(newMK, dek, dekAAD(r.id, r.ver, newKeyVer))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE credentials SET key_version=?, wrapped_key=? WHERE id=?`, newKeyVer, reWrapped, r.id); err != nil {
				return err
			}
		}

		vrows, err := tx.QueryContext(ctx, `SELECT credential_id, version, key_version, wrapped_key FROM credential_versions`)
		if err != nil {
			return err
		}
		var vers []credRow
		for vrows.Next() {
			var r credRow
			if err := vrows.Scan(&r.id, &r.ver, &r.keyVer, &r.wrapped); err != nil {
				_ = vrows.Close()
				return err
			}
			vers = append(vers, r)
		}
		_ = vrows.Close()

		for _, r := range vers {
			dek, err := openWithAAD(oldMK, r.wrapped, dekAAD(r.id, r.ver, r.keyVer))
			if err != nil {
				return fmt.Errorf("unwrap version dek for %s v%d: %w", r.id, r.ver, err)
			}
			reWrapped, err := sealWithAAD(newMK, dek, dekAAD(r.id, r.ver, newKeyVer))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE credential_versions SET key_version=?, wrapped_key=? WHERE credential_id=? AND version=?`, newKeyVer, reWrapped, r.id, r.ver); err != nil {
				return err
			}
		}

		_, err = tx.ExecContext(ctx, `
			UPDATE vault_meta
			SET active_key_version=?, key_id=?, kdf_params_json=?, wrapped_master_key=?, verify_nonce=?, verify_ciphertext=?, updated_at=?
			WHERE id=1
		`, newKeyVer, newKeyID, kdfJSON, wrappedMaster, nonce, ct, store.NowMillis())
		return err
	})
	if err != nil {
		return err
	}

	if v.mode == "auto" {
		if err := writeKeyFile(v.keyFilePath, newMK); err != nil {
			return fmt.Errorf("persist rotated master key file: %w", err)
		}
	}
	v.masterKey = newMK
	v.activeKeyVersion = newKeyVer
	v.keyID = newKeyID
	return nil
}

// CreateCredential encrypts secretBytes with a fresh random DEK and stores it in credentials + credential_versions.
func (v *Vault) CreateCredential(ctx context.Context, ownerID, name, kind string, secretBytes []byte) (*store.Credential, error) {
	v.mu.RLock()
	if !v.initialized || len(v.masterKey) != 32 {
		v.mu.RUnlock()
		return nil, ErrVaultLocked
	}
	mk := append([]byte(nil), v.masterKey...)
	keyVer := v.activeKeyVersion
	v.mu.RUnlock()

	id := store.NewID("crd")
	ver := 1
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	wrappedDEK, err := sealWithAAD(mk, dek, dekAAD(id, ver, keyVer))
	if err != nil {
		return nil, err
	}
	sealedVal, err := sealWithAAD(dek, secretBytes, valAAD(id, kind, ver))
	if err != nil {
		return nil, err
	}
	now := store.NowMillis()

	err = v.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO credentials(id, owner_id, name, kind, version, key_version, wrapped_key, sealed_value, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?)
		`, id, ownerID, name, kind, ver, keyVer, wrappedDEK, sealedVal, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO credential_versions(credential_id, version, key_version, wrapped_key, sealed_value, created_at)
			VALUES(?,?,?,?,?,?)
		`, id, ver, keyVer, wrappedDEK, sealedVal, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &store.Credential{
		ID:         id,
		OwnerID:    ownerID,
		Name:       name,
		Kind:       kind,
		Version:    ver,
		KeyVersion: keyVer,
		UpdatedAt:  now,
	}, nil
}

// UpdateCredential rotates the secret value of an existing credential, incrementing its version.
func (v *Vault) UpdateCredential(ctx context.Context, id, ownerID string, secretBytes []byte) (*store.Credential, error) {
	v.mu.RLock()
	if !v.initialized || len(v.masterKey) != 32 {
		v.mu.RUnlock()
		return nil, ErrVaultLocked
	}
	mk := append([]byte(nil), v.masterKey...)
	keyVer := v.activeKeyVersion
	v.mu.RUnlock()

	var cred store.Credential
	err := v.db.SQL.QueryRowContext(ctx, `
		SELECT id, owner_id, name, kind, version FROM credentials WHERE id=? AND owner_id=? AND revoked_at IS NULL
	`, id, ownerID).Scan(&cred.ID, &cred.OwnerID, &cred.Name, &cred.Kind, &cred.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	newVer := cred.Version + 1
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	wrappedDEK, err := sealWithAAD(mk, dek, dekAAD(id, newVer, keyVer))
	if err != nil {
		return nil, err
	}
	sealedVal, err := sealWithAAD(dek, secretBytes, valAAD(id, cred.Kind, newVer))
	if err != nil {
		return nil, err
	}
	now := store.NowMillis()

	err = v.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE credentials SET version=?, key_version=?, wrapped_key=?, sealed_value=?, updated_at=? WHERE id=?
		`, newVer, keyVer, wrappedDEK, sealedVal, now, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO credential_versions(credential_id, version, key_version, wrapped_key, sealed_value, created_at)
			VALUES(?,?,?,?,?,?)
		`, id, newVer, keyVer, wrappedDEK, sealedVal, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	cred.Version = newVer
	cred.KeyVersion = keyVer
	cred.UpdatedAt = now
	return &cred, nil
}

// DecryptCredential unwraps and returns the plaintext secret bytes for internal engine execution only.
func (v *Vault) DecryptCredential(ctx context.Context, id string) ([]byte, error) {
	v.mu.RLock()
	if !v.initialized || len(v.masterKey) != 32 {
		v.mu.RUnlock()
		return nil, ErrVaultLocked
	}
	mk := append([]byte(nil), v.masterKey...)
	v.mu.RUnlock()

	var (
		kind       string
		ver        int
		keyVer     int
		wrappedKey []byte
		sealedVal  []byte
		revokedAt  sql.NullInt64
	)
	err := v.db.SQL.QueryRowContext(ctx, `
		SELECT kind, version, key_version, wrapped_key, sealed_value, revoked_at FROM credentials WHERE id=?
	`, id).Scan(&kind, &ver, &keyVer, &wrappedKey, &sealedVal, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if revokedAt.Valid {
		return nil, errors.New("credential is revoked")
	}
	dek, err := openWithAAD(mk, wrappedKey, dekAAD(id, ver, keyVer))
	if err != nil {
		return nil, fmt.Errorf("unwrap dek: %w", err)
	}
	plain, err := openWithAAD(dek, sealedVal, valAAD(id, kind, ver))
	if err != nil {
		return nil, fmt.Errorf("open credential: %w", err)
	}
	return plain, nil
}

// SealArbitrary encrypts an arbitrary payload (such as a hook script body) using envelope encryption bound to aadTag.
func (v *Vault) SealArbitrary(aadTag string, plaintext []byte) (keyVer int, wrappedDEK, sealed []byte, err error) {
	v.mu.RLock()
	if !v.initialized || len(v.masterKey) != 32 {
		v.mu.RUnlock()
		return 0, nil, nil, ErrVaultLocked
	}
	mk := append([]byte(nil), v.masterKey...)
	keyVer = v.activeKeyVersion
	v.mu.RUnlock()

	dek := make([]byte, 32)
	if _, err = rand.Read(dek); err != nil {
		return 0, nil, nil, err
	}
	wrappedDEK, err = sealWithAAD(mk, dek, []byte(fmt.Sprintf("duobei:blob-dek:%s:%d", aadTag, keyVer)))
	if err != nil {
		return 0, nil, nil, err
	}
	sealed, err = sealWithAAD(dek, plaintext, []byte("duobei:blob-val:"+aadTag))
	if err != nil {
		return 0, nil, nil, err
	}
	return keyVer, wrappedDEK, sealed, nil
}

// OpenArbitrary decrypts an arbitrary envelope-encrypted payload bound to aadTag.
func (v *Vault) OpenArbitrary(aadTag string, keyVer int, wrappedDEK, sealed []byte) ([]byte, error) {
	v.mu.RLock()
	if !v.initialized || len(v.masterKey) != 32 {
		v.mu.RUnlock()
		return nil, ErrVaultLocked
	}
	mk := append([]byte(nil), v.masterKey...)
	v.mu.RUnlock()

	dek, err := openWithAAD(mk, wrappedDEK, []byte(fmt.Sprintf("duobei:blob-dek:%s:%d", aadTag, keyVer)))
	if err != nil {
		return nil, err
	}
	return openWithAAD(dek, sealed, []byte("duobei:blob-val:"+aadTag))
}

func dekAAD(id string, ver, keyVer int) []byte {
	return []byte(fmt.Sprintf("duobei:dek:%s:%d:%d", id, ver, keyVer))
}

func valAAD(id, kind string, ver int) []byte {
	return []byte(fmt.Sprintf("duobei:val:%s:%s:%d", id, kind, ver))
}

func sealWithAAD(key, plaintext, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plaintext, aad)
	out := make([]byte, len(nonce)+len(ct))
	copy(out, nonce)
	copy(out[len(nonce):], ct)
	return out, nil
}

func openWithAAD(key, blob, aad []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(blob) < ns+gcm.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	return gcm.Open(nil, blob[:ns], blob[ns:], aad)
}

func sealCanary(mk []byte, keyID string, keyVer int) ([]byte, []byte, error) {
	block, err := aes.NewCipher(mk)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	aad := []byte(fmt.Sprintf("duobei:canary:%s:%d", keyID, keyVer))
	ct := gcm.Seal(nil, nonce, []byte(verifyPlaintext), aad)
	return nonce, ct, nil
}

func verifyMasterKey(mk []byte, keyID string, keyVer int, nonce, ct []byte) error {
	if len(mk) != 32 {
		return ErrInvalidMasterKey
	}
	block, err := aes.NewCipher(mk)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	aad := []byte(fmt.Sprintf("duobei:canary:%s:%d", keyID, keyVer))
	plain, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil || string(plain) != verifyPlaintext {
		return ErrInvalidMasterKey
	}
	return nil
}

func wrapWithPassphrase(mk []byte, passphrase string) (KDFParams, []byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return KDFParams{}, nil, err
	}
	params := KDFParams{
		Algorithm: "argon2id",
		Time:      3,
		Memory:    64 * 1024,
		Threads:   4,
		SaltB64:   base64.RawStdEncoding.EncodeToString(salt),
	}
	kek := argon2.IDKey([]byte(passphrase), salt, params.Time, params.Memory, params.Threads, 32)
	wrapped, err := sealWithAAD(kek, mk, []byte("duobei:master-wrap"))
	return params, wrapped, err
}

func unwrapWithPassphrase(wrapped []byte, passphrase string, params KDFParams) ([]byte, error) {
	salt, err := base64.RawStdEncoding.DecodeString(params.SaltB64)
	if err != nil {
		return nil, err
	}
	kek := argon2.IDKey([]byte(passphrase), salt, params.Time, params.Memory, params.Threads, 32)
	return openWithAAD(kek, wrapped, []byte("duobei:master-wrap"))
}

func keyFingerprint(mk []byte) string {
	sum := sha256.Sum256(mk)
	return "mk_" + hex.EncodeToString(sum[:6])
}

func readKeyFile(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("master key path not configured")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseKeyMaterial(string(raw))
}

func parseKeyMaterial(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) == 64 {
		b, err := hex.DecodeString(trimmed)
		if err == nil && len(b) == 32 {
			return b, nil
		}
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(b) == 32 {
		return b, nil
	}
	if len(s) == 32 {
		return []byte(s), nil
	}
	return nil, errors.New("invalid 32-byte master key encoding")
}

func writeKeyFile(path string, mk []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(hex.EncodeToString(mk)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
