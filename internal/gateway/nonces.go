package gateway

import (
	"sync"
	"time"
)

const maxUsedNonces = 8192

type nonceEntry struct {
	value string
	until time.Time
}

// Each entry lives for the full challenge lifetime plus the v1 replay grace
// period after acceptance. This gives FIFO ordering even if proofs arrive out
// of order. Use a separate lock; never scan all connections or all nonces.
type nonceWindow struct {
	mu    sync.Mutex
	used  map[string]struct{}
	queue [maxUsedNonces]nonceEntry
	head  int
}

func (w *nonceWindow) consume(value string, expiresAt int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	if now.UnixMilli() >= expiresAt {
		return false
	}
	if w.used == nil {
		w.used = make(map[string]struct{})
	}
	// Limit work per call even after a long idle period. Refuse new proofs
	// on saturation rather than evicting a still-valid replay marker.
	for i := 0; i < 32 && len(w.used) > 0; i++ {
		old := &w.queue[w.head]
		if now.Before(old.until) {
			break
		}
		delete(w.used, old.value)
		*old = nonceEntry{}
		w.head = (w.head + 1) % len(w.queue)
	}
	if _, exists := w.used[value]; exists || len(w.used) == len(w.queue) {
		return false
	}
	index := (w.head + len(w.used)) % len(w.queue)
	w.queue[index] = nonceEntry{value: value, until: now.Add(challengeTTL + time.Minute)}
	w.used[value] = struct{}{}
	return true
}
