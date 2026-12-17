package vault_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func TestVaultAutoManualAndRotation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO users(id,login,password_hash) VALUES('u1','admin','hash')`)

	keyFile := filepath.Join(dir, "keys", "master.key")
	v := vault.New(db, keyFile)
	if err := v.InitAuto(ctx); err != nil {
		t.Fatalf("InitAuto: %v", err)
	}

	cred, err := v.CreateCredential(ctx, "u1", "repo-pass", "restic_password", []byte("super-secret-pass"))
	if err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}

	// Simulate restart with wrong key file -> must stay locked and never reset data
	wrongKeyFile := filepath.Join(dir, "keys", "wrong.key")
	_ = os.WriteFile(wrongKeyFile, []byte("0000000000000000000000000000000000000000000000000000000000000000\n"), 0o600)
	vWrong := vault.New(db, wrongKeyFile)
	if err := vWrong.LoadAndTryUnlock(ctx); err != nil {
		t.Fatalf("LoadAndTryUnlock: %v", err)
	}
	if vWrong.IsUnlocked() {
		t.Fatalf("vault must remain locked with wrong master key")
	}
	if _, err := vWrong.DecryptCredential(ctx, cred.ID); !errors.Is(err, vault.ErrVaultLocked) {
		t.Fatalf("expected ErrVaultLocked, got %v", err)
	}

	// Restart with correct key file -> auto-unlocks and decrypts credential
	vGood := vault.New(db, keyFile)
	if err := vGood.LoadAndTryUnlock(ctx); err != nil || !vGood.IsUnlocked() {
		t.Fatalf("expected auto unlock with valid key file: err=%v status=%+v", err, vGood.Status())
	}
	plain, err := vGood.DecryptCredential(ctx, cred.ID)
	if err != nil || string(plain) != "super-secret-pass" {
		t.Fatalf("decrypt mismatch: %q err=%v", string(plain), err)
	}

	// Rotate master key and verify credential still decrypts
	if err := vGood.RotateMasterKey(ctx, ""); err != nil {
		t.Fatalf("RotateMasterKey: %v", err)
	}
	plain2, err := vGood.DecryptCredential(ctx, cred.ID)
	if err != nil || string(plain2) != "super-secret-pass" {
		t.Fatalf("decrypt after rotation mismatch: %q err=%v", string(plain2), err)
	}

	// Switch to manual mode, lock, unlock with wrong & right passphrase
	if err := vGood.SwitchMode(ctx, "manual", "my-vault-passphrase"); err != nil {
		t.Fatalf("SwitchMode manual: %v", err)
	}
	vGood.Lock()
	if err := vGood.Unlock(ctx, "wrong-pass", ""); !errors.Is(err, vault.ErrInvalidMasterKey) {
		t.Fatalf("expected ErrInvalidMasterKey, got %v", err)
	}
	if err := vGood.Unlock(ctx, "my-vault-passphrase", ""); err != nil {
		t.Fatalf("manual unlock failed: %v", err)
	}
	plain3, err := vGood.DecryptCredential(ctx, cred.ID)
	if err != nil || string(plain3) != "super-secret-pass" {
		t.Fatalf("decrypt after manual unlock mismatch: %q err=%v", string(plain3), err)
	}
}
