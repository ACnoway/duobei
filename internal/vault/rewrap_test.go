package vault

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/ACnoway/duobei/internal/store"
)

func newEnvelopeVault(t *testing.T) *Vault {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "vault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.SQL.Exec(`
		INSERT INTO users(id,login,password_hash) VALUES('u','user','hash');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json) VALUES('n','u','node',X'01','{}');
		INSERT INTO hooks(id,owner_id,name,node_id,phase,active_rev,created_at) VALUES('h','u','hook','n','pre',2,0)`)
	if err != nil {
		t.Fatal(err)
	}
	v := New(db, filepath.Join(dir, "master.key"))
	if err := v.InitAuto(t.Context()); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRewrapAllEnvelopes(t *testing.T) {
	ctx := t.Context()
	v := newEnvelopeVault(t)
	cred, err := v.CreateCredential(ctx, "u", "repo", "pass", []byte("old"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.UpdateCredential(ctx, cred.ID, "u", []byte("new")); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Seed envelopes using the exact pre-rotation tags, including an inactive hook revision.
	err = v.WithEnvelopeTx(ctx, func(tx *EnvelopeTx) error {
		for rev := 1; rev <= 2; rev++ {
			kv, wrapped, sealed, err := tx.Seal(fmt.Sprintf("h:v%d", rev), []byte(fmt.Sprintf("body%d", rev)))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO hook_versions(hook_id,rev,digest,key_version,wrapped_key,sealed_body,created_at) VALUES('h',?,'digest',?,?,?,0)`, rev, kv, wrapped, sealed); err != nil {
				return err
			}
		}
		kv, wrapped, sealed, err := tx.Seal("signing:sgn", priv)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO signing_keys(id,owner_id,public_key_b64,key_version,wrapped_key,sealed_private,created_at) VALUES('sgn','u',?,?,?,?,0)`, base64.StdEncoding.EncodeToString(pub), kv, wrapped, sealed)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := v.RotateMasterKey(ctx, ""); err != nil {
			t.Fatal(err)
		}
	}
	v = New(v.db, v.keyFilePath)
	if err := v.LoadAndTryUnlock(ctx); err != nil || !v.IsUnlocked() {
		t.Fatalf("restart: %v", err)
	}
	if p, err := v.DecryptCredential(ctx, cred.ID); err != nil || string(p) != "new" {
		t.Fatalf("current credential: %v", err)
	}
	for rev, want := range []string{"old", "new"} {
		var kv int
		var wrapped, sealed []byte
		if err := v.db.SQL.QueryRow(`SELECT key_version,wrapped_key,sealed_value FROM credential_versions WHERE credential_id=? AND version=?`, cred.ID, rev+1).Scan(&kv, &wrapped, &sealed); err != nil || kv != 3 {
			t.Fatalf("history version %d: %v", kv, err)
		}
		dek, err := openWithAAD(v.masterKey, wrapped, dekAAD(cred.ID, rev+1, kv))
		if err != nil {
			t.Fatal(err)
		}
		if p, err := openWithAAD(dek, sealed, valAAD(cred.ID, "pass", rev+1)); err != nil || string(p) != want {
			t.Fatalf("history revision %d: %v", rev+1, err)
		}
	}
	for _, tc := range []struct {
		query, tag string
		want       []byte
	}{
		{`SELECT key_version,wrapped_key,sealed_body FROM hook_versions WHERE rev=1`, "h:v1", []byte("body1")},
		{`SELECT key_version,wrapped_key,sealed_body FROM hook_versions WHERE rev=2`, "h:v2", []byte("body2")},
		{`SELECT key_version,wrapped_key,sealed_private FROM signing_keys`, "signing:sgn", priv},
	} {
		var kv int
		var wrapped, sealed []byte
		if err := v.db.SQL.QueryRow(tc.query).Scan(&kv, &wrapped, &sealed); err != nil || kv != 3 {
			t.Fatalf("%s key version %d: %v", tc.tag, kv, err)
		}
		if p, err := v.OpenArbitrary(tc.tag, kv, wrapped, sealed); err != nil || !bytes.Equal(p, tc.want) {
			t.Fatalf("%s: %v", tc.tag, err)
		}
	}
}

func TestRewrapCorruptSigningKeyRollsBack(t *testing.T) {
	ctx := t.Context()
	v := newEnvelopeVault(t)
	cred, err := v.CreateCredential(ctx, "u", "name", "pass", []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.db.SQL.Exec(`INSERT INTO signing_keys VALUES('broken','u','public',1,X'01',X'02',0)`); err != nil {
		t.Fatal(err)
	}
	if err := v.RotateMasterKey(ctx, ""); err == nil {
		t.Fatal("rotation ignored corrupt envelope")
	}
	if err := v.LoadAndTryUnlock(ctx); err != nil || v.Status().ActiveKeyVersion != 1 {
		t.Fatalf("unexpected metadata after failed rotation: %v", err)
	}
	if p, err := v.DecryptCredential(ctx, cred.ID); err != nil || string(p) != "value" {
		t.Fatalf("prior envelope not restored: %v", err)
	}
}

func TestEnvelopeTxHoldsKeyAndRejectsStaleVault(t *testing.T) {
	ctx := t.Context()
	v := newEnvelopeVault(t)
	stale := New(v.db, v.keyFilePath)
	if err := stale.LoadAndTryUnlock(ctx); err != nil || !stale.IsUnlocked() {
		t.Fatalf("second vault: %v", err)
	}
	if err := v.WithEnvelopeTx(ctx, func(tx *EnvelopeTx) error {
		if _, _, _, err := tx.Seal("h:v1", []byte("body")); err != nil {
			return err
		}
		if v.mu.TryLock() {
			v.mu.Unlock()
			return errors.New("key unlocked before commit")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := v.RotateMasterKey(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := stale.CreateCredential(ctx, "u", "name", "pass", []byte("value")); !errors.Is(err, ErrInvalidMasterKey) {
		t.Fatalf("stale credential write: %v", err)
	}
	if err := stale.WithEnvelopeTx(ctx, func(*EnvelopeTx) error { return nil }); !errors.Is(err, ErrInvalidMasterKey) {
		t.Fatalf("stale envelope transaction: %v", err)
	}
}
