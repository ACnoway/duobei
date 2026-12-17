package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/ACnoway/duobei/internal/store"
)

func checkMetaWrite(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("vault metadata changed or not written")
	}
	return nil
}

func manualEnvelope(mk []byte, pass string) (sql.NullString, []byte, error) {
	if len(pass) < 8 {
		return sql.NullString{}, nil, errors.New("passphrase must be at least 8 characters")
	}
	params, wrapped, err := wrapWithPassphrase(mk, pass)
	if err != nil {
		return sql.NullString{}, nil, err
	}
	check, err := unwrapWithPassphrase(wrapped, pass, params)
	defer clear(check)
	if err != nil || !bytes.Equal(check, mk) {
		return sql.NullString{}, nil, ErrInvalidMasterKey
	}
	b, err := json.Marshal(params)
	return sql.NullString{String: string(b), Valid: true}, wrapped, err
}

func syncKeyDir(path string) error {
	if runtime.GOOS == "windows" { // Windows does not support Sync on directory handles.
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// Never truncate an existing key (including a secret mounted by the operator).
func createKeyFile(path string, mk []byte) error {
	if path == "" {
		return errors.New("master key path not configured")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(hex.EncodeToString(mk) + "\n")
	if err := errors.Join(writeErr, f.Sync(), f.Close(), syncKeyDir(path)); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	check, err := readKeyFile(path)
	defer clear(check)
	if err != nil || !bytes.Equal(check, mk) {
		return errors.Join(ErrInvalidMasterKey, err)
	}
	return nil
}

// The old key is retained until the FULL-synchronous SQLite commit. A restart
// uses the committed canary, never filenames or timestamps, to decide which
// file to use. Only sidecars produced for this key version may be recovered.
func (v *Vault) recoverFiles(mode, id string, ver int, nonce, ct []byte) error {
	p := v.keyFilePath
	if p == "" {
		return nil
	}
	matches := func(path string) bool {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		key, err := readKeyFile(path)
		defer clear(key)
		return err == nil && verifyMasterKey(key, id, ver, nonce, ct) == nil
	}
	if mode == "manual" {
		// Only a verified, retired auto key can be removed here.
		for _, candidate := range []string{p + ".retiring", p + ".next"} {
			if matches(candidate) {
				if err := removeSidecar(candidate); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if matches(p) {
		return nil
	}
	for _, candidate := range []string{p + ".retiring", p + ".next"} {
		if matches(candidate) {
			return promoteKey(candidate, p)
		}
	}
	return nil
}

func promoteKey(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return syncKeyDir(to)
}

func removeSidecar(p string) error {
	if err := os.Remove(p); err != nil {
		return err
	}
	return syncKeyDir(p)
}

// These transitions are infrequent. Pin a connection so FULL applies only to
// this transaction, not to regular writes on the pooled SQLite connection.
func (v *Vault) transition(ctx context.Context, mode string, next []byte, ver int, pass string) error {
	var kdf sql.NullString
	var wrapped []byte
	var err error
	if mode == "manual" {
		kdf, wrapped, err = manualEnvelope(next, pass)
		if err != nil {
			return err
		}
	}
	id := keyFingerprint(next)
	nonce, ct, err := sealCanary(next, id, ver)
	if err != nil {
		return err
	}
	conn, err := v.db.SQL.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var oldSync int
	if err := conn.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&oldSync); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA synchronous=FULL`); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA synchronous=%d", oldSync))
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if ver != v.activeKeyVersion {
		if err := rewrapAll(ctx, tx, v.masterKey, next, ver); err != nil {
			return err
		}
	}
	if err := checkMetaWrite(tx.ExecContext(ctx, `UPDATE vault_meta SET mode=?, active_key_version=?, key_id=?,
		kdf_params_json=?, wrapped_master_key=?, verify_nonce=?, verify_ciphertext=?, updated_at=?
		WHERE id=1 AND mode=? AND active_key_version=? AND key_id=?`, mode, ver, id, kdf, wrapped, nonce, ct,
		store.NowMillis(), v.mode, v.activeKeyVersion, v.keyID)); err != nil {
		return err
	}
	p := v.keyFilePath
	if v.mode == "auto" {
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("auto mode requires a writable regular master key file for transitions")
		}
		key, err := readKeyFile(p)
		defer clear(key)
		if err != nil || !bytes.Equal(key, v.masterKey) {
			return ErrInvalidMasterKey
		}
	}
	var finish func() error
	switch {
	case mode == "auto":
		if p == "" {
			return errors.New("master key path not configured")
		}
		if v.mode != "auto" {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				return errors.New("refusing to overwrite existing master key file")
			}
		}
		if err := createKeyFile(p+".next", next); err != nil {
			return fmt.Errorf("stage master key: %w", err)
		}
		finish = func() error { return promoteKey(p+".next", p) }
	case v.mode == "auto":
		if _, err := os.Lstat(p + ".retiring"); !os.IsNotExist(err) {
			return errors.New("retiring key path is unavailable")
		}
		if err := promoteKey(p, p+".retiring"); err != nil {
			v.lockAfterTransition("key retirement failed; restart to reconcile key files")
			return err
		}
		finish = func() error { return removeSidecar(p + ".retiring") }
	}
	if err := tx.Commit(); err != nil {
		// A commit error can be ambiguous. Do not discard either file.
		v.lockAfterTransition("vault commit failed; restart to reconcile key files")
		return err
	}
	if finish != nil {
		if err := finish(); err != nil {
			v.lockAfterTransition("vault committed; restart to reconcile key files")
			return fmt.Errorf("%s: %w", v.lockReason, err)
		}
	}
	fresh := append([]byte(nil), next...)
	clear(v.masterKey)
	v.masterKey, v.mode, v.activeKeyVersion, v.keyID = fresh, mode, ver, id
	return nil
}

func (v *Vault) lockAfterTransition(reason string) {
	clear(v.masterKey)
	v.masterKey, v.lockReason = nil, reason
}

func (v *Vault) SwitchMode(ctx context.Context, mode, passphrase string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.initialized || len(v.masterKey) != 32 {
		return ErrVaultLocked
	}
	if mode != "auto" && mode != "manual" {
		return errors.New("invalid vault mode")
	}
	if mode == "auto" && v.mode == "auto" {
		return nil
	}
	return v.transition(ctx, mode, v.masterKey, v.activeKeyVersion, passphrase)
}

func (v *Vault) RotateMasterKey(ctx context.Context, passphrase string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.initialized || len(v.masterKey) != 32 {
		return ErrVaultLocked
	}
	next := make([]byte, 32)
	defer clear(next)
	if _, err := rand.Read(next); err != nil {
		return err
	}
	return v.transition(ctx, v.mode, next, v.activeKeyVersion+1, passphrase)
}
