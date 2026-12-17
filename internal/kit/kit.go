package kit

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

const kitHeaderMagic = "DUOBEI-KIT-V1"

type EncryptedKitEnvelope struct {
	Magic      string `json:"magic"`
	Algorithm  string `json:"algorithm"`
	KDF        string `json:"kdf"`
	Time       uint32 `json:"time"`
	Memory     uint32 `json:"memory"`
	Threads    uint8  `json:"threads"`
	SaltB64    string `json:"salt"`
	NonceB64   string `json:"nonce"`
	CipherB64  string `json:"ciphertext"`
	ExportedAt string `json:"exportedAt"`
}

type ExportResult struct {
	ID            string `json:"id"`
	RepoID        string `json:"repoId"`
	DownloadToken string `json:"downloadToken"`
	DownloadURL   string `json:"downloadUrl"`
	ExpiresAt     int64  `json:"expiresAt"`
	FilePath      string `json:"-"`
}

type SelfBackupResult struct {
	ID              string `json:"id"`
	FilePath        string `json:"filePath"`
	SHA256          string `json:"sha256"`
	Bytes           int64  `json:"bytes"`
	SchemaVersion   int    `json:"schemaVersion"`
	VaultKeyVersion int    `json:"vaultKeyVersion"`
	CreatedAt       int64  `json:"createdAt"`
}

// ExportRepositoryKit generates a per-destination Recovery Kit encrypted with an independent passphrase.
// Contains ONLY that destination's credentials, manifest signing public keys, batch index, and native CLI manual.
func ExportRepositoryKit(ctx context.Context, db *store.DB, v *vault.Vault, repoID, actor, kitPassphrase, outDir string) (*ExportResult, error) {
	if !v.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	if len(kitPassphrase) < 8 {
		return nil, errors.New("recovery kit passphrase must be at least 8 characters")
	}

	var (
		repoName, locator, origin, epKind, epCfg string
		nativeID, secretRef                      sql.NullString
		credVersion                              int
		ownerID                                  string
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT r.name, r.locator, r.origin, r.native_id, r.secret_ref, e.kind, e.config_json, e.owner_id,
		       COALESCE(c.version, 1)
		FROM repositories r
		JOIN endpoints e ON e.id = r.endpoint_id
		LEFT JOIN credentials c ON c.id = r.secret_ref
		WHERE r.id=?
	`, repoID).Scan(&repoName, &locator, &origin, &nativeID, &secretRef, &epKind, &epCfg, &ownerID, &credVersion)
	if err != nil {
		return nil, fmt.Errorf("load repository for kit export: %w", err)
	}

	repoPassword := ""
	keyIDs := []string{}
	if secretRef.Valid {
		b, err := v.DecryptCredential(ctx, secretRef.String)
		if err != nil {
			return nil, fmt.Errorf("decrypt repository password: %w", err)
		}
		repoPassword = string(b)
		keyIDs = append(keyIDs, secretRef.String)
	}

	// Collect signing public keys belonging to this owner (so offline archives can be signature-verified!)
	signingKeys := []map[string]string{}
	skRows, err := db.SQL.QueryContext(ctx, `SELECT id, public_key_b64 FROM signing_keys WHERE owner_id=?`, ownerID)
	if err == nil {
		for skRows.Next() {
			var sid, pub string
			if skRows.Scan(&sid, &pub) == nil {
				signingKeys = append(signingKeys, map[string]string{"signerId": sid, "publicKeyBase64": pub})
				keyIDs = append(keyIDs, sid)
			}
		}
		_ = skRows.Close()
	}

	// Collect all batches/replicas stored in this single destination
	type batchIndexEntry struct {
		BatchID    string `json:"batchId"`
		ReplicaID  string `json:"replicaId"`
		CapturedAt string `json:"capturedAt"`
		Format     string `json:"format"`
		Locator    string `json:"locator"`
		State      string `json:"state"`
		Meta       any    `json:"meta,omitempty"`
	}
	index := []batchIndexEntry{}
	rRows, err := db.SQL.QueryContext(ctx, `
		SELECT r.id, r.batch_id, b.captured_at, r.format, r.locator, r.state, r.meta_json
		FROM replicas r
		JOIN batches b ON b.id = r.batch_id
		WHERE r.repo_id=? AND r.state <> 'forgotten'
		ORDER BY b.captured_at DESC
	`, repoID)
	if err == nil {
		for rRows.Next() {
			var rplID, batID, format, loc, state, metaStr string
			var capAt int64
			if rRows.Scan(&rplID, &batID, &capAt, &format, &loc, &state, &metaStr) == nil {
				var meta any
				_ = json.Unmarshal([]byte(metaStr), &meta)
				index = append(index, batchIndexEntry{
					BatchID:    batID,
					ReplicaID:  rplID,
					CapturedAt: time.UnixMilli(capAt).UTC().Format(time.RFC3339),
					Format:     format,
					Locator:    loc,
					State:      state,
					Meta:       meta,
				})
			}
		}
		_ = rRows.Close()
	}

	endpointDoc, _ := json.MarshalIndent(map[string]any{
		"repoId":      repoID,
		"repoName":    repoName,
		"nativeId":    nativeID.String,
		"origin":      origin,
		"endpoint":    map[string]any{"kind": epKind, "config": json.RawMessage(epCfg)},
		"locator":     locator,
		"exportedAt":  time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	credsDoc, _ := json.MarshalIndent(map[string]any{
		"resticRepository": locator,
		"resticPassword":   repoPassword,
		"note":             "For tar_zst_age archives, combine with your offline-stored age private identity key.",
	}, "", "  ")
	pubKeysDoc, _ := json.MarshalIndent(signingKeys, "", "  ")
	indexDoc, _ := json.MarshalIndent(index, "", "  ")

	manual := fmt.Sprintf(`# Duobei Independent Recovery Manual — %s (%s)

This Recovery Kit allows complete restoration WITHOUT the Duobei panel, source VPS A, or storage pool B.
Keep the Kit passphrase and any external age private key separate from this file.

## 1. Online Restic Repository Restore
export RESTIC_REPOSITORY="%s"
export RESTIC_PASSWORD="<see repo_credentials.json>"
restic snapshots
restic check --read-data
restic restore <EXACT_SNAPSHOT_ID_FROM_batches_index.json> --target /path/to/empty-restore-dir

## 2. Offline Signed Multi-Part Archive Restore
1. Verify manifest.sig against manifest.json using the Ed25519 public key in manifest_verify_pubkeys.json.
2. Verify every part's SHA-256 listed in manifest.json: sha256sum part-*
3. Reassemble in order:
   - tar_zst:     cat part-* | zstd -d | tar -xf - -C /path/to/empty-restore-dir
   - tar_zst_age: cat part-* | age -d -i /path/to/age-identity.txt | zstd -d | tar -xf - -C /path/to/empty-restore-dir
   - restic_tar:  cat part-* | tar -xf - -C /tmp/restored-repo && RESTIC_REPOSITORY=/tmp/restored-repo restic check --read-data && restic restore <targetSnapshotId> --target /path/to/empty-restore-dir
`, repoName, repoID, locator)

	bundleFiles := map[string][]byte{
		"README_RECOVERY.md":          []byte(manual),
		"endpoint.json":               endpointDoc,
		"repo_credentials.json":       credsDoc,
		"manifest_verify_pubkeys.json": pubKeysDoc,
		"batches_index.json":          indexDoc,
	}

	tarGzBytes, err := packTarGz(bundleFiles)
	if err != nil {
		return nil, err
	}
	encryptedBytes, err := EncryptKitBytes(tarGzBytes, kitPassphrase)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, err
	}
	exportID := store.NewID("kit")
	outPath := filepath.Join(outDir, exportID+".duobei-kit.enc")
	if err := os.WriteFile(outPath, encryptedBytes, 0o600); err != nil {
		return nil, err
	}

	tokBuf := make([]byte, 24)
	_, _ = rand.Read(tokBuf)
	dlToken := hex.EncodeToString(tokBuf)
	now := store.NowMillis()
	expiresAt := now + int64(15*time.Minute/time.Millisecond)
	keyIDsJSON, _ := json.Marshal(keyIDs)

	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO kit_exports(id, repo_id, key_ids_json, credential_version, download_token_hash, file_path, expires_at, actor, exported_at)
		VALUES(?,?,?,?,?,?,?,?,?)
	`, exportID, repoID, string(keyIDsJSON), credVersion, auth.HashToken(dlToken), outPath, expiresAt, actor, now)
	if err != nil {
		_ = os.Remove(outPath)
		return nil, err
	}

	return &ExportResult{
		ID:            exportID,
		RepoID:        repoID,
		DownloadToken: dlToken,
		DownloadURL:   fmt.Sprintf("/api/v1/kits/%s/download?token=%s", exportID, dlToken),
		ExpiresAt:     expiresAt,
		FilePath:      outPath,
	}, nil
}

// EncryptKitBytes wraps plaintext bundle bytes with Argon2id + AES-256-GCM.
func EncryptKitBytes(plaintext []byte, passphrase string) ([]byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	const (
		t   = uint32(3)
		mem = uint32(64 * 1024)
		p   = uint8(4)
	)
	key := argon2.IDKey([]byte(passphrase), salt, t, mem, p, 32)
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
	ct := gcm.Seal(nil, nonce, plaintext, []byte(kitHeaderMagic))
	env := EncryptedKitEnvelope{
		Magic:      kitHeaderMagic,
		Algorithm:  "AES-256-GCM",
		KDF:        "argon2id",
		Time:       t,
		Memory:     mem,
		Threads:    p,
		SaltB64:    base64.RawStdEncoding.EncodeToString(salt),
		NonceB64:   base64.RawStdEncoding.EncodeToString(nonce),
		CipherB64:  base64.StdEncoding.EncodeToString(ct),
		ExportedAt: time.Now().UTC().Format(time.RFC3339),
	}
	return json.MarshalIndent(env, "", "  ")
}

// DecryptRecoveryKit decrypts a standalone .duobei-kit.enc file using only the independent passphrase
// and returns all embedded recovery files (zero panel dependency!).
func DecryptRecoveryKit(encBytes []byte, passphrase string) (map[string][]byte, error) {
	var env EncryptedKitEnvelope
	if err := json.Unmarshal(encBytes, &env); err != nil {
		return nil, fmt.Errorf("parse kit envelope: %w", err)
	}
	if env.Magic != kitHeaderMagic {
		return nil, errors.New("unrecognized recovery kit format")
	}
	salt, err := base64.RawStdEncoding.DecodeString(env.SaltB64)
	if err != nil {
		return nil, err
	}
	nonce, err := base64.RawStdEncoding.DecodeString(env.NonceB64)
	if err != nil {
		return nil, err
	}
	ct, err := base64.StdEncoding.DecodeString(env.CipherB64)
	if err != nil {
		return nil, err
	}
	key := argon2.IDKey([]byte(passphrase), salt, env.Time, env.Memory, env.Threads, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, []byte(kitHeaderMagic))
	if err != nil {
		return nil, errors.New("invalid recovery kit passphrase or corrupted kit")
	}
	return unpackTarGz(plain)
}

// CreatePanelSelfBackup exports a consistent SQLite snapshot of the control plane (without master key)
// along with SHA-256 checksum and rebuild metadata.
func CreatePanelSelfBackup(ctx context.Context, db *store.DB, vaultStatus vault.Status, actor, outDir string) (*SelfBackupResult, error) {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, err
	}
	id := store.NewID("sbk")
	dbDest := filepath.Join(outDir, id+".sqlite")
	if err := db.BackupTo(ctx, dbDest); err != nil {
		return nil, fmt.Errorf("consistent sqlite backup: %w", err)
	}
	raw, err := os.ReadFile(dbDest)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	sumHex := hex.EncodeToString(sum[:])
	schemaVer, _ := db.SchemaVersion(ctx)
	now := store.NowMillis()

	manifest := map[string]any{
		"id":              id,
		"dbFile":          filepath.Base(dbDest),
		"sha256":          sumHex,
		"bytes":           len(raw),
		"schemaVersion":   schemaVer,
		"vaultMode":       vaultStatus.Mode,
		"vaultKeyVersion": vaultStatus.ActiveKeyVersion,
		"vaultKeyId":      vaultStatus.KeyID,
		"createdAt":       time.UnixMilli(now).UTC().Format(time.RFC3339),
		"rebuildNote":     "Restore this SQLite file with your separately-stored master key or manual passphrase; start panel in paused mode to reconcile agents before resuming schedules.",
	}
	mBytes, _ := json.MarshalIndent(manifest, "", "  ")
	_ = os.WriteFile(filepath.Join(outDir, id+".manifest.json"), mBytes, 0o600)

	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO self_backups(id, actor, file_path, sha256, bytes, schema_version, vault_key_version, created_at)
		VALUES(?,?,?,?,?,?,?,?)
	`, id, actor, dbDest, sumHex, int64(len(raw)), schemaVer, vaultStatus.ActiveKeyVersion, now)
	if err != nil {
		return nil, err
	}
	return &SelfBackupResult{
		ID:              id,
		FilePath:        dbDest,
		SHA256:          sumHex,
		Bytes:           int64(len(raw)),
		SchemaVersion:   schemaVer,
		VaultKeyVersion: vaultStatus.ActiveKeyVersion,
		CreatedAt:       now,
	}, nil
}

func packTarGz(files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o600,
			Size:    int64(len(content)),
			ModTime: time.Now().UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unpackTarGz(data []byte) (map[string][]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(io.LimitReader(tr, 16<<20))
		if err != nil {
			return nil, err
		}
		out[hdr.Name] = b
	}
	return out, nil
}
