package patrol

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/outbound"
)

var fields = map[string][]string{
	"telegram": {"chatId"},
	"webhook":  {"url"},
	"email":    {"smtpHost", "smtpPort", "from", "to", "username"},
}

var botTokenPattern = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{1,128}$`)

// Validate both submitted configurations and legacy rows before delivery. A
// channel may not select a different Telegram origin or supply a cleartext key.
func ChannelConfig(channel string, raw []byte, secret string) (map[string]string, error) {
	invalid := errors.New("invalid notification configuration")
	var cfg map[string]string
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg == nil {
		return nil, invalid
	}
	for k, v := range cfg {
		allowed := false
		for _, f := range fields[channel] {
			if k == f {
				allowed = true
				break
			}
		}
		if !allowed || strings.ContainsAny(v, "\r\n\x00") {
			return nil, invalid
		}
	}
	switch channel {
	case "telegram":
		if !botTokenPattern.MatchString(secret) || strings.TrimSpace(cfg["chatId"]) == "" {
			return nil, invalid
		}
	case "webhook":
		u, err := url.Parse(cfg["url"])
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || secret != "" {
			return nil, invalid
		}
	case "email":
		if cfg["smtpHost"] == "" || (cfg["username"] == "") != (secret == "") {
			return nil, invalid
		}
		if cfg["smtpPort"] == "" {
			cfg["smtpPort"] = "587"
		}
		if port, err := strconv.ParseUint(cfg["smtpPort"], 10, 16); err != nil || port == 0 {
			return nil, invalid
		}
		for _, k := range []string{"from", "to"} {
			addr, err := mail.ParseAddress(cfg[k])
			if err != nil || addr.Address != cfg[k] {
				return nil, invalid
			}
		}
	default:
		return nil, invalid
	}
	return cfg, nil
}

// Do not echo raw configuration, even from records predating validation.
func PublicChannelConfig(channel string, raw []byte) map[string]string {
	var cfg map[string]string
	result := make(map[string]string)
	if json.Unmarshal(raw, &cfg) != nil {
		return result
	}
	for _, key := range fields[channel] {
		if key == "url" {
			continue
		} // webhook URLs can contain credentials
		if v, ok := cfg[key]; ok {
			result[key] = v
		}
	}
	return result
}

func sendMail(ctx context.Context, cfg map[string]string, password, event, dedupe string, payload map[string]any) error {
	if strings.ContainsAny(event+dedupe, "\r\n\x00") {
		return errors.New("invalid mail subject")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	host := cfg["smtpHost"]
	conn, err := outbound.DialContext(ctx, "tcp", net.JoinHostPort(host, cfg["smtpPort"]))
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
		return err
	}
	if user := cfg["username"]; user != "" {
		if err := c.Auth(smtp.PlainAuth("", user, password, host)); err != nil {
			return err
		}
	}
	if err := c.Mail(cfg["from"]); err != nil {
		return err
	}
	if err := c.Rcpt(cfg["to"]); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	subject := mime.QEncoding.Encode("UTF-8", fmt.Sprintf("[Duobei] %s (%s)", event, dedupe))
	if _, err := fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\n\r\n%v\r\n", cfg["from"], cfg["to"], subject, payload); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
