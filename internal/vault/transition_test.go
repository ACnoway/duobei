package vault

import (
	"bytes"
	"os"
	"testing"
)

func TestTransitionRecovery(t *testing.T) {
	ctx := t.Context()
	v := newEnvelopeVault(t)
	p := v.keyFilePath
	old := append([]byte(nil), v.masterKey...)
	if err := os.Mkdir(p+".next", 0700); err != nil {
		t.Fatal(err)
	}
	if err := v.RotateMasterKey(ctx, ""); err == nil {
		t.Fatal("rotation succeeded without staging storage")
	}
	restart := func(ver int) {
		t.Helper()
		v = New(v.db, p)
		if err := v.LoadAndTryUnlock(ctx); err != nil || !v.IsUnlocked() || v.Status().ActiveKeyVersion != ver {
			t.Fatalf("restart: %v %+v", err, v.Status())
		}
	}
	restart(1)
	if err := os.Remove(p + ".next"); err != nil {
		t.Fatal(err)
	}
	if err := v.RotateMasterKey(ctx, ""); err != nil {
		t.Fatal(err)
	}
	// Simulate interruption between SQLite commit and promotion.
	if err := os.Rename(p, p+".next"); err != nil {
		t.Fatal(err)
	}
	if err := createKeyFile(p, old); err != nil {
		t.Fatal(err)
	}
	restart(2)
	if key, err := readKeyFile(p); err != nil || !bytes.Equal(key, v.masterKey) || bytes.Equal(key, old) {
		t.Fatal("committed key was not promoted")
	}
	// A failed switch to manual must still be recoverable in auto mode.
	if err := os.Rename(p, p+".retiring"); err != nil {
		t.Fatal(err)
	}
	restart(2)
	if err := v.SwitchMode(ctx, "manual", "manual-pass"); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{p, p + ".retiring", p + ".next"} {
		if _, err := os.Lstat(file); !os.IsNotExist(err) {
			t.Fatal("manual mode retained key material")
		}
	}
	if err := createKeyFile(p+".retiring", v.masterKey); err != nil {
		t.Fatal(err)
	}
	v = New(v.db, p)
	if err := v.LoadAndTryUnlock(ctx); err != nil || v.IsUnlocked() {
		t.Fatalf("manual restart: %v", err)
	}
	if _, err := os.Stat(p + ".retiring"); !os.IsNotExist(err) {
		t.Fatal("manual recovery retained retired key")
	}
	if err := v.Unlock(ctx, "manual-pass", ""); err != nil {
		t.Fatal(err)
	}
	if err := v.SwitchMode(ctx, "auto", ""); err != nil {
		t.Fatal(err)
	}
	restart(2)
}
