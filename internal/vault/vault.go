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

	if err := v.recoverFiles(mode, keyID, activeKeyVersion, verifyNonce, verifyCipher); err != nil {
		return err
	}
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

func (v *Vault) InitAuto(ctx context.Context) error {
	return v.InitWith(ctx, "auto", "", nil)
}

// InitManual initializes the vault in manual unlock mode using an Argon2id-wrapped master key.
func (v *Vault) InitManual(ctx context.Context, passphrase string) error {
	return v.InitWith(ctx, "manual", passphrase, nil)
}

// InitWith publishes in-memory state only after the account and vault commit together.
func (v *Vault) InitWith(ctx context.Context, mode, passphrase string, insertAdmin func(*sql.Tx) error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.initialized {
		return errors.New("vault already initialized")
	}
	var mk, wrapped []byte
	var kdf sql.NullString
	var err error
	switch mode {
	case "auto":
		mk, err = readKeyFile(v.keyFilePath)
		if os.IsNotExist(err) {
			mk = make([]byte, 32)
			if _, err = rand.Read(mk); err == nil {
				err = createKeyFile(v.keyFilePath, mk)
			}
		}
	case "manual":
		if len(passphrase) < 8 {
			return errors.New("vault passphrase must be at least 8 characters")
		}
		mk = make([]byte, 32)
		if _, err = rand.Read(mk); err == nil {
			kdf, wrapped, err = manualEnvelope(mk, passphrase)
		}
	default:
		return errors.New("invalid vault mode")
	}
	if err != nil {
		return err
	}
	keyID := keyFingerprint(mk)
	nonce, ct, err := sealCanary(mk, keyID, 1)
	if err != nil {
		return err
	}

	err = v.db.WithTx(ctx, func(tx *sql.Tx) error {
		if insertAdmin != nil {
			if err := insertAdmin(tx); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO vault_meta(id, mode, active_key_version, key_id, kdf_params_json, wrapped_master_key, verify_nonce, verify_ciphertext, updated_at)
			VALUES(1, ?, 1, ?, ?, ?, ?, ?, ?)
		`, mode, keyID, kdf, wrapped, nonce, ct, store.NowMillis())
		return checkMetaWrite(res, err)
	})
	if err != nil {
		clear(mk)
		return err
	}
	v.initialized = true
	v.mode = mode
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

// CreateCredential encrypts secretBytes with a fresh random DEK and stores it in credentials + credential_versions.
func (v *Vault) CreateCredential(ctx context.Context, ownerID, name, kind string, secretBytes []byte) (*store.Credential, error) {
	var cred *store.Credential
	err := v.WithEnvelopeTx(ctx, func(tx *EnvelopeTx) error {
		var err error
		cred, err = tx.CreateCredential(ctx, ownerID, name, kind, secretBytes)
		return err
	})
	if err != nil {
		return nil, err
	}
	return cred, nil
}

// CreateCredential lets a resource and its new secret commit together.
func (tx *EnvelopeTx) CreateCredential(ctx context.Context, ownerID, name, kind string, secretBytes []byte) (*store.Credential, error) {
	mk := tx.v.masterKey
	keyVer := tx.v.activeKeyVersion

	id := store.NewID("crd")
	ver := 1
	dek := make([]byte, 32)
	defer clear(dek)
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

	row, err := tx.ExecContext(ctx, `
		INSERT INTO credentials(id, owner_id, name, kind, version, key_version, wrapped_key, sealed_value, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)
	`, id, ownerID, name, kind, ver, keyVer, wrappedDEK, sealedVal, now)
	if err != nil {
		return nil, err
	}
	if n, err := row.RowsAffected(); err != nil || n != 1 {
		return nil, errors.New("credential not persisted")
	}
	row, err = tx.ExecContext(ctx, `
		INSERT INTO credential_versions(credential_id, version, key_version, wrapped_key, sealed_value, created_at)
		VALUES(?,?,?,?,?,?)
	`, id, ver, keyVer, wrappedDEK, sealedVal, now)
	if err != nil {
		return nil, err
	}
	if n, err := row.RowsAffected(); err != nil || n != 1 {
		return nil, errors.New("credential version not persisted")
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
	defer v.mu.RUnlock()
	if !v.initialized || len(v.masterKey) != 32 {
		return nil, ErrVaultLocked
	}
	mk := v.masterKey
	keyVer := v.activeKeyVersion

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
	defer clear(dek)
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
		if err := checkEnvelopeKey(ctx, tx, mk, keyVer); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE credentials SET version=?, key_version=?, wrapped_key=?, sealed_value=?, updated_at=?
			WHERE id=? AND version=? AND owner_id=? AND revoked_at IS NULL
		`, newVer, keyVer, wrappedDEK, sealedVal, now, id, cred.Version, ownerID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return store.ErrConflict
		}
		_, err = tx.ExecContext(ctx, `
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

// CloudKind is reserved for panel-managed Rclone connections. Do not allow
// these secrets to be reused as repository passwords, notifications or kits.
const CloudKind = "duobei_rclone_v1"

func (v *Vault) DecryptCloud(ctx context.Context, id string) ([]byte, error) {
	return v.decryptCredential(ctx, id, true)
}

// DecryptCredential unwraps and returns the plaintext secret bytes for internal engine execution only.
func (v *Vault) DecryptCredential(ctx context.Context, id string) ([]byte, error) {
	return v.decryptCredential(ctx, id, false)
}

func (v *Vault) decryptCredential(ctx context.Context, id string, cloud bool) ([]byte, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.initialized || len(v.masterKey) != 32 {
		return nil, ErrVaultLocked
	}
	mk := v.masterKey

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
	if (kind == CloudKind) != cloud {
		return nil, store.ErrNotFound
	}
	if revokedAt.Valid {
		return nil, errors.New("credential is revoked")
	}
	dek, err := openWithAAD(mk, wrappedKey, dekAAD(id, ver, keyVer))
	if err != nil {
		return nil, fmt.Errorf("unwrap dek: %w", err)
	}
	defer clear(dek)
	plain, err := openWithAAD(dek, sealedVal, valAAD(id, kind, ver))
	if err != nil {
		return nil, fmt.Errorf("open credential: %w", err)
	}
	return plain, nil
}

// EnvelopeTx is valid only inside WithEnvelopeTx. Use the supplied transaction
// for all DB operations and never re-enter the Vault from its callback.
type EnvelopeTx struct {
	*sql.Tx
	v *Vault
}

// WithEnvelopeTx takes the vault lock BEFORE acquiring the sole DB connection,
// keeping the key stable through lookup/decryption or encryption/commit.
func (v *Vault) WithEnvelopeTx(ctx context.Context, fn func(*EnvelopeTx) error) error {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.initialized || len(v.masterKey) != 32 {
		return ErrVaultLocked
	}
	return v.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := checkEnvelopeKey(ctx, tx, v.masterKey, v.activeKeyVersion); err != nil {
			return err
		}
		return fn(&EnvelopeTx{Tx: tx, v: v})
	})
}

// SealArbitrary is for in-memory envelopes only. Persist through WithEnvelopeTx.
func (v *Vault) SealArbitrary(aadTag string, plaintext []byte) (keyVer int, wrappedDEK, sealed []byte, err error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.initialized || len(v.masterKey) != 32 {
		return 0, nil, nil, ErrVaultLocked
	}
	return (&EnvelopeTx{v: v}).Seal(aadTag, plaintext)
}

func (tx *EnvelopeTx) Seal(aadTag string, plaintext []byte) (keyVer int, wrappedDEK, sealed []byte, err error) {
	keyVer = tx.v.activeKeyVersion
	dek := make([]byte, 32)
	defer clear(dek)
	if _, err = rand.Read(dek); err != nil {
		return 0, nil, nil, err
	}
	wrappedDEK, err = sealWithAAD(tx.v.masterKey, dek, blobDEKAAD(aadTag, keyVer))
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
	defer v.mu.RUnlock()
	if !v.initialized || len(v.masterKey) != 32 {
		return nil, ErrVaultLocked
	}
	return (&EnvelopeTx{v: v}).Open(aadTag, keyVer, wrappedDEK, sealed)
}

func (tx *EnvelopeTx) Open(aadTag string, keyVer int, wrappedDEK, sealed []byte) ([]byte, error) {
	dek, err := openWithAAD(tx.v.masterKey, wrappedDEK, blobDEKAAD(aadTag, keyVer))
	if err != nil {
		return nil, err
	}
	defer clear(dek)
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
	if len(nonce) != gcm.NonceSize() {
		return ErrInvalidMasterKey
	}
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
	if params.Algorithm != "argon2id" || params.Time != 3 || params.Memory != 64*1024 || params.Threads != 4 {
		return nil, ErrInvalidMasterKey
	}
	salt, err := base64.RawStdEncoding.DecodeString(params.SaltB64)
	if err != nil || len(salt) != 16 {
		return nil, ErrInvalidMasterKey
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
