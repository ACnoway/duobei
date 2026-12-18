package gateway

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ACnoway/duobei/internal/protocol"
)

func TestEnrollRequestLimit(t *testing.T) {
	g := New(nil, "")
	for _, tc := range []struct {
		body string
		want int
	}{
		{"{}" + strings.Repeat(" ", maxHandshakeBytes-2), http.StatusUnprocessableEntity},
		{"{}" + strings.Repeat(" ", maxHandshakeBytes-1), http.StatusRequestEntityTooLarge},
		{"{}{}", http.StatusBadRequest},
	} {
		r := httptest.NewRequest(http.MethodPost, "/agent/v1/enroll", strings.NewReader(tc.body))
		r.ContentLength = -1
		w := httptest.NewRecorder()
		g.HandleEnroll(w, r)
		if w.Code != tc.want {
			t.Fatalf("body size %d: got %d want %d", len(tc.body), w.Code, tc.want)
		}
	}
}

func TestNonceWindowBoundAndExpiry(t *testing.T) {
	var w nonceWindow
	deadline := time.Now().Add(challengeTTL).UnixMilli()
	if w.consume("expired", 0) {
		t.Fatal("expired nonce accepted")
	}
	for i := 0; i < maxUsedNonces; i++ {
		if !w.consume(strconv.Itoa(i), deadline) {
			t.Fatalf("capacity reached after %d entries", i)
		}
	}
	if w.consume("extra", deadline) || len(w.used) != maxUsedNonces {
		t.Fatal("window did not enforce capacity")
	}
	w.queue[0].until = time.Time{}
	if !w.consume("extra", deadline) || w.head != 1 {
		t.Fatal("expired entry did not make room")
	}
	w.queue[1].until = time.Time{}
	if w.consume("extra", deadline) || w.consume("2", deadline) {
		t.Fatal("live nonce accepted twice after wraparound")
	}
}

func TestHandshakeLimitsProofAndHeartbeat(t *testing.T) {
	g, _ := taskGateway(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.SQL.Exec(`UPDATE nodes SET public_key=? WHERE id='owner'`, []byte(pub)); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(g.HandleConnect))
	defer ts.Close()
	dial := func() *websocket.Conn {
		t.Helper()
		dialer := websocket.Dialer{WriteBufferSize: maxHandshakeBytes + 4096}
		ws, _, err := dialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.Close() })
		_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		return ws
	}
	write := func(ws *websocket.Conn, kind string, payload any) {
		t.Helper()
		if err := ws.WriteJSON(protocol.Envelope{V: 1, Type: kind, Payload: mustRaw(payload)}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(ws *websocket.Conn, kind string) protocol.Envelope {
		t.Helper()
		var env protocol.Envelope
		if err := ws.ReadJSON(&env); err != nil || env.Type != kind {
			t.Fatalf("expected %s, got %s (%v)", kind, env.Type, err)
		}
		return env
	}
	for _, kind := range []string{protocol.TypeHello, protocol.TypeProof} {
		ws := dial()
		if kind == protocol.TypeProof {
			write(ws, protocol.TypeHello, protocol.HelloPayload{NodeID: "owner"})
			read(ws, protocol.TypeChallenge)
		}
		write(ws, kind, strings.Repeat("x", maxHandshakeBytes))
		if _, _, err := ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
			t.Fatalf("oversized %s: expected close 1009, got %v", kind, err)
		}
	}
	for _, valid := range []bool{false, true} {
		ws := dial()
		write(ws, protocol.TypeHello, protocol.HelloPayload{NodeID: "owner"})
		var ch protocol.ChallengePayload
		if err := json.Unmarshal(read(ws, protocol.TypeChallenge).Payload, &ch); err != nil {
			t.Fatal(err)
		}
		proof := protocol.ProofPayload{ConnectionID: ch.ConnectionID, Nonce: ch.Nonce}
		if valid {
			proof.SignatureB64 = protocol.SignChallenge(priv, ch.ServerID, ch.NodeID, ch.ConnectionID, ch.Nonce, ch.ExpiresAt)
		}
		write(ws, protocol.TypeProof, proof)
		if valid {
			read(ws, protocol.TypeReady)
		} else {
			read(ws, protocol.TypeError)
		}
		g.nonces.mu.Lock()
		_, used := g.nonces.used[ch.Nonce]
		g.nonces.mu.Unlock()
		if used != valid {
			t.Fatalf("proof valid=%t, registered=%t", valid, used)
		}
		if !valid {
			continue
		}
		for range 2 {
			write(ws, protocol.TypeHeartbeat, nil)
			hb := read(ws, protocol.TypeHeartbeat)
			if hb.NodeID != ch.NodeID || hb.Generation != 1 || hb.AttemptID != "" {
				t.Fatalf("unexpected heartbeat response: %+v", hb)
			}
		}
	}
}
