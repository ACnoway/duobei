package api

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// A global window also bounds the map to 30 entries. Use the TCP peer, not
// forwarded headers supplied by an untrusted caller. Never queue Argon2 work.
type authBudget struct {
	mu            sync.Mutex
	until         time.Time
	peers         map[string]int
	used, running int
}

func (b *authBudget) take(peer string, now time.Time) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !now.Before(b.until) {
		b.until = now.Add(time.Minute)
		b.used = 0
		b.peers = make(map[string]int)
	}
	if b.used >= 30 || b.peers[peer] >= 8 {
		return int((b.until.Sub(now) + time.Second - 1) / time.Second)
	}
	if b.running >= 2 {
		return 1
	}
	b.peers[peer]++
	b.used++
	b.running++
	return 0
}

func (b *authBudget) acquire(w http.ResponseWriter, r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	if seconds := b.take(peer, time.Now()); seconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeErr(w, r, http.StatusTooManyRequests, "AUTH_RATE_LIMITED", "认证请求过多，请稍后重试", "", "", true)
		return false
	}
	return true
}

func (b *authBudget) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running--
}
