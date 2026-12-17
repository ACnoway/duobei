package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func TestSetupAtomicRetry(t *testing.T) {
	for _, mode := range []string{"auto", "manual"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			db, err := store.Open(ctx, filepath.Join(root, "panel.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			tokenPath := filepath.Join(root, "setup.token")
			keyDir := filepath.Join(root, "keys")
			keyPath := filepath.Join(keyDir, "master.key")
			s := &Server{db: db, auth: auth.NewService(db, tokenPath), vault: vault.New(db, keyPath)}
			token, _, err := s.auth.EnsureSetupToken(ctx)
			if err != nil {
				t.Fatal(err)
			}
			setup := func(tok, requestedMode, pass string, want int) {
				t.Helper()
				body, err := json.Marshal(map[string]string{
					"setupToken": tok, "login": "admin", "password": "test-password",
					"vaultMode": requestedMode, "vaultPassphrase": pass,
				})
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				s.handleSetup(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/setup", bytes.NewReader(body)))
				if w.Code != want {
					t.Fatalf("setup: got %d, want %d", w.Code, want)
				}
				for _, secret := range []string{token, "test-password", "test-passphrase", "password_hash", "passwordHash", "argon2id"} {
					if strings.Contains(w.Body.String(), secret) {
						t.Fatal("sensitive setup response")
					}
				}
				if want == http.StatusCreated || want == http.StatusConflict {
					return
				}
				var users, meta int
				if err := db.SQL.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM users), (SELECT COUNT(*) FROM vault_meta)`).Scan(&users, &meta); err != nil {
					t.Fatal(err)
				}
				if users != 0 || meta != 0 || s.vault.Status().Initialized {
					t.Fatalf("partial setup: users=%d, vault_meta=%d", users, meta)
				}
				if raw, err := os.ReadFile(tokenPath); err != nil || strings.TrimSpace(string(raw)) != token {
					t.Fatal("failed setup consumed the token")
				}
			}

			requestedMode := mode
			passphrase := "test-passphrase"
			if mode == "auto" {
				requestedMode = "" // legacy clients omit the mode
				passphrase = ""
				setup("wrong", "auto", "", 403)
				setup(token, "unknown", "", 422)
				if _, err := os.Stat(keyDir); !os.IsNotExist(err) {
					t.Fatal("invalid request reached key generation")
				}
				// A regular file in place of the key directory also fails when running as root.
				if err := os.WriteFile(keyDir, nil, 0600); err != nil {
					t.Fatal(err)
				}
				setup(token, requestedMode, "", 500)
				if err := os.Remove(keyDir); err != nil {
					t.Fatal(err)
				}
			} else {
				setup(token, mode, "short", 422)
			}

			// Whichever insert happens second must roll back the first, too.
			for _, table := range []string{"vault_meta", "users"} {
				if _, err := db.SQL.ExecContext(ctx, `CREATE TRIGGER fail_setup BEFORE INSERT ON `+table+` BEGIN SELECT RAISE(ABORT, 'setup rollback'); END`); err != nil {
					t.Fatal(err)
				}
				setup(token, requestedMode, passphrase, 500)
				if _, err := db.SQL.ExecContext(ctx, `DROP TRIGGER fail_setup`); err != nil {
					t.Fatal(err)
				}
			}
			setup(token, requestedMode, passphrase, 201)
			if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
				t.Fatal("successful setup did not consume the token")
			}
			setup(token, requestedMode, passphrase, 409)
			v := vault.New(db, keyPath)
			if err := v.LoadAndTryUnlock(ctx); err != nil {
				t.Fatal(err)
			}
			if mode == "manual" {
				if err := v.Unlock(ctx, "test-passphrase", ""); err != nil {
					t.Fatal(err)
				}
			}
			if status := v.Status(); !status.Initialized || status.Locked || status.Mode != mode {
				t.Fatal("committed vault could not be reopened")
			}
		})
	}
}
