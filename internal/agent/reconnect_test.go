package agent

import (
	"testing"
	"time"
)

func TestReconnectBackoffResetAndCap(t *testing.T) {
	var b reconnectBackoff
	for _, base := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		low := base * time.Second
		if d := b.next(); d < low || d > min(low+low/2, 60*time.Second) {
			t.Fatalf("base %v: unexpected retry delay %v", low, d)
		}
	}
	b.ready()
	if d := b.next(); d < time.Second || d > 1500*time.Millisecond {
		t.Fatalf("ready did not reset retry delay: %v", d)
	}
}
