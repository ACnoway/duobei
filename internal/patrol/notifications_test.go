package patrol

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestNotificationConfig(t *testing.T) {
	for _, test := range []struct{ ch, cfg, secret string }{
		{"telegram", `{"chatId":"123","apiBase":"https://example.com"}`, "123:dummy"},
		{"telegram", `{"chatId":"123","botToken":"legacy"}`, ""},
		{"telegram", `{"chatId":"123"}`, "123:invalid/path"},
		{"webhook", `{"url":"http://user@example.com/"}`, ""},
		{"email", `{"smtpHost":"mail.example.org","from":"a@example.org","to":"b@example.org\r\nBcc: c@example.org"}`, ""},
		{"email", `{"smtpHost":"mail.example.org","from":"a@example.org","to":"b@example.org","username":"user"}`, ""},
	} {
		if _, err := ChannelConfig(test.ch, []byte(test.cfg), test.secret); err == nil {
			t.Errorf("accepted invalid %s config", test.ch)
		}
	}
	if _, err := ChannelConfig("telegram", []byte(`{"chatId":"123"}`), "123:dummy"); err != nil {
		t.Fatal(err)
	}
	if got := PublicChannelConfig("telegram", []byte(`{"chatId":"123","apiBase":"http://example.org","botToken":"legacy"}`)); len(got) != 1 || got["chatId"] != "123" {
		t.Fatal("legacy secrets exposed")
	}
}

func TestSMTPBoundedExchange(t *testing.T) {
	t.Setenv("DUOBEI_OUTBOUND_ALLOW_CIDRS", "127.0.0.1/32")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]string{"smtpHost": host, "smtpPort": port, "from": "a@example.org", "to": "b@example.org"}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if err := sendMail(ctx, cfg, "", "alert", "bad\r\nsubject", nil); err == nil || err.Error() != "invalid mail subject" {
		t.Fatal("invalid subject was not rejected before dial")
	}
	start := time.Now()
	if err := sendMail(ctx, cfg, "", "alert", "test", nil); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("stalled greeting not bounded: %v", err)
	}
}
