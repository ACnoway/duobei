package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAuthBudgetLimitsAndReset(t *testing.T) {
	var b authBudget
	now := time.Unix(1, 0)
	if b.take("a", now) != 0 || b.take("b", now) != 0 || b.take("c", now) != 1 {
		t.Fatal("concurrency limit not enforced")
	}
	b.release()
	b.release()
	for i := 1; i < 8; i++ {
		if b.take("a", now) != 0 {
			t.Fatal("limited too early")
		}
		b.release()
	}
	if b.take("a", now) != 60 {
		t.Fatal("peer limit not enforced")
	}
	for i := 0; i < 21; i++ {
		if b.take(fmt.Sprint(i), now) != 0 {
			t.Fatal("global limit too early")
		}
		b.release()
	}
	if b.take("new", now) != 60 || b.take("a", now.Add(time.Minute)) != 0 {
		t.Fatal("global limit or reset failed")
	}
}

func TestAuthBudgetSharedByHandlers(t *testing.T) {
	s := new(Server)
	for range 8 {
		if s.authBudget.take("192.0.2.1", time.Now()) != 0 {
			t.Fatal("unexpected throttle")
		}
		s.authBudget.release()
	}
	for _, handler := range []http.HandlerFunc{s.handleLogin, s.handleSetup, s.handleVaultUnlock, s.handleVaultMode, s.handleVaultRotate} {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = "192.0.2.1:4321"
		r.Header.Set("X-Forwarded-For", "192.0.2.2")
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != 429 || w.Header().Get("Retry-After") == "" {
			t.Fatalf("missing throttle: %d", w.Code)
		}
	}
}
