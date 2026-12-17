package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/store"
)

func TestSetupTokenAndCookieCSRF(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	file := filepath.Join(root, "setup.token")
	a := auth.NewService(db, file)
	setup := func(tok string) error {
		_, err := a.SetupAdmin(ctx, tok, "admin", "test-password", "test")
		return err
	}
	if err := setup(""); !errors.Is(err, auth.ErrInvalidSetupToken) {
		t.Fatalf("unloaded token: %v", err)
	}
	if err := os.WriteFile(file, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{file, filepath.Join(file, "token")} {
		if _, _, err := auth.NewService(db, p).EnsureSetupToken(ctx); err == nil {
			t.Fatalf("accepted invalid token location %s", p)
		}
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	tok, needed, err := a.EnsureSetupToken(ctx)
	if err != nil || !needed || tok == "" {
		t.Fatalf("create token: %v", err)
	}
	a = auth.NewService(db, file)
	if loaded, _, err := a.EnsureSetupToken(ctx); err != nil || loaded != tok {
		t.Fatalf("reload token: %v", err)
	}
	if err := setup(""); !errors.Is(err, auth.ErrInvalidSetupToken) {
		t.Fatalf("empty token: %v", err)
	}
	if err := setup(tok); err != nil {
		t.Fatal(err)
	}
	if err := setup(tok); !errors.Is(err, auth.ErrAlreadyInitialized) {
		t.Fatalf("reused token: %v", err)
	}
	raw, session, err := a.Login(ctx, "admin", "test-password", "test")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{auth: a}
	h := s.requireAuth(true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for i, tc := range []struct {
		cookie bool
		authz  string
		csrf   string
		want   int
	}{
		{true, "Basic proxy", "", 403},
		{true, "Bearer " + raw, "wrong", 403},
		{true, "Basic proxy", session.CSRFToken, 204},
		{false, "Bearer " + raw, "", 204},
		{false, "Basic proxy", "", 401},
	} {
		r := httptest.NewRequest("POST", "/", nil)
		if tc.cookie {
			r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: raw})
		}
		r.Header.Set("Authorization", tc.authz)
		r.Header.Set("X-CSRF-Token", tc.csrf)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("case %d: got %d want %d", i, w.Code, tc.want)
		}
	}
}
