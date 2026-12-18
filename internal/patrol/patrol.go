package patrol

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/smtp"
	"path/filepath"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

type PatrolResult struct {
	PolicyID        string `json:"policyId"`
	RepoID          string `json:"repoId"`
	Kind            string `json:"kind"` // structural, read_data
	Passed          bool   `json:"passed"`
	EvidenceExpired bool   `json:"evidenceExpired"`
	Message         string `json:"message"`
	AlertAction     string `json:"alertAction"` // none, fired, deduplicated, recovered
	CheckedAt       int64  `json:"checkedAt"`
}

// RunPatrol executes a repository health check (structural or full read-data) and checks evidence freshness,
// emitting deduplicated firing or recovery alerts across configured Webhook/Telegram/Email channels.
func RunPatrol(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, workDir, policyID, actor string) (*PatrolResult, error) {
	if !v.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	var (
		ownerID, repoID, kind string
		maxAgeHours           int
		locator               string
		secretRef             sql.NullString
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT p.owner_id, p.repo_id, p.kind, p.max_evidence_age_hours, r.locator, r.secret_ref
		FROM patrol_policies p
		JOIN repositories r ON r.id = p.repo_id
		JOIN endpoints e ON e.id=r.endpoint_id AND e.owner_id=p.owner_id
		JOIN credentials c ON c.id=r.secret_ref AND c.owner_id=p.owner_id AND c.revoked_at IS NULL
		WHERE p.id = ? AND p.owner_id=? AND r.detached_at IS NULL
	`, policyID, actor).Scan(&ownerID, &repoID, &kind, &maxAgeHours, &locator, &secretRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load patrol policy: %w", err)
	}
	if !secretRef.Valid {
		return nil, fmt.Errorf("repository %s missing secret_ref", repoID)
	}
	passBytes, err := v.DecryptCredential(ctx, secretRef.String)
	if err != nil {
		return nil, err
	}

	now := store.NowMillis()
	// Check whether existing check evidence has already expired prior to this patrol run
	var latestPassedAt sql.NullInt64
	_ = db.SQL.QueryRowContext(ctx, `
		SELECT MAX(c.checked_at)
		FROM checks c
		JOIN replicas r ON r.id = c.replica_id
		WHERE r.repo_id = ? AND c.passed = 1
	`, repoID).Scan(&latestPassedAt)

	evidenceExpired := false
	if maxAgeHours > 0 && latestPassedAt.Valid {
		ageMs := now - latestPassedAt.Int64
		if ageMs > int64(maxAgeHours)*3600*1000 {
			evidenceExpired = true
		}
	}

	readData := kind == "read_data"
	cacheDir := filepath.Join(workDir, "cache", "patrol-"+repoID)
	chkRes, chkErr := restic.CheckRepo(ctx, locator, string(passBytes), cacheDir, readData)

	passed := chkErr == nil && chkRes != nil && chkRes.Passed
	msg := "patrol check passed"
	if chkErr != nil {
		msg = chkErr.Error()
	} else if chkRes != nil {
		msg = chkRes.SafeMessage
	}

	state := "healthy"
	if !passed {
		state = "failed"
	} else if evidenceExpired {
		// Check passed now, so record fresh evidence on active replicas in this repo
		evidenceExpired = false
	}

	_, _ = db.SQL.ExecContext(ctx, `UPDATE patrol_policies SET last_run_at=?, last_state=? WHERE id=? AND owner_id=?`, now, state, policyID, actor)

	// Record check evidence against latest replica of this repository (if any)
	var latestReplicaID string
	if err := db.SQL.QueryRowContext(ctx, `
		SELECT id FROM replicas WHERE repo_id=? AND state <> 'forgotten' ORDER BY rowid DESC LIMIT 1
	`, repoID).Scan(&latestReplicaID); err == nil {
		passedInt := 0
		if passed {
			passedInt = 1
		}
		chkKind := "restic_check"
		if readData {
			chkKind = "restic_check_read_data"
		}
		evid, _ := json.Marshal(map[string]any{"policyId": policyID, "message": msg})
		_, _ = db.SQL.ExecContext(ctx, `
			INSERT INTO checks(id, replica_id, kind, passed, checked_at, evidence_json)
			VALUES(?,?,?,?,?,?)
		`, store.NewID("chk"), latestReplicaID, chkKind, passedInt, now, string(evid))
	}

	dedupeKey := fmt.Sprintf("patrol:%s:%s", policyID, repoID)
	alertAction := ReportAlertState(ctx, db, v, ownerID, dedupeKey, passed, map[string]any{
		"policyId": policyID, "repoId": repoID, "kind": kind, "passed": passed, "message": msg,
	})

	return &PatrolResult{
		PolicyID:        policyID,
		RepoID:          repoID,
		Kind:            kind,
		Passed:          passed,
		EvidenceExpired: evidenceExpired,
		Message:         msg,
		AlertAction:     alertAction,
		CheckedAt:       now,
	}, nil
}

// ReportAlertState implements deduplicated alert firing & automatic recovery notification across
// Webhook, Telegram, and Email channels.
func ReportAlertState(ctx context.Context, db *store.DB, v *vault.Vault, ownerID, dedupeKey string, healthy bool, payload map[string]any) string {
	now := store.NowMillis()
	var active int
	err := db.SQL.QueryRowContext(ctx, `SELECT active FROM alert_states WHERE dedupe_key=?`, dedupeKey).Scan(&active)
	exists := err == nil

	if !healthy {
		if exists && active == 1 {
			// Already firing -> deduplicate!
			return "deduplicated"
		}
		_, _ = db.SQL.ExecContext(ctx, `
			INSERT INTO alert_states(dedupe_key, active, last_triggered_at) VALUES(?, 1, ?)
			ON CONFLICT(dedupe_key) DO UPDATE SET active=1, last_triggered_at=excluded.last_triggered_at
		`, dedupeKey, now)
		DispatchMultiChannel(ctx, db, v, ownerID, "patrol_failed", dedupeKey, payload)
		return "fired"
	}

	// Healthy now: send recovery notification only if previously active!
	if exists && active == 1 {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE alert_states SET active=0, last_recovered_at=? WHERE dedupe_key=?`, now, dedupeKey)
		DispatchMultiChannel(ctx, db, v, ownerID, "patrol_recovered", dedupeKey, payload)
		return "recovered"
	}
	return "none"
}

// DispatchMultiChannel delivers an alert event to all enabled Webhook, Telegram, and Email channels.
// Delivery failures never mask or overwrite the underlying backup/patrol error.
func DispatchMultiChannel(ctx context.Context, db *store.DB, v *vault.Vault, ownerID, eventKind, dedupeKey string, payload map[string]any) int {
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT id, channel, config_json, secret_ref FROM notification_channels WHERE owner_id=? AND enabled=1
	`, ownerID)
	if err != nil {
		return 0
	}
	type chRow struct {
		id, channel, cfgJSON string
		secretRef            sql.NullString
	}
	var channels []chRow
	for rows.Next() {
		var r chRow
		if rows.Scan(&r.id, &r.channel, &r.cfgJSON, &r.secretRef) == nil {
			channels = append(channels, r)
		}
	}
	_ = rows.Close()

	delivered := 0
	client := &http.Client{Timeout: 8 * time.Second}

	for _, ch := range channels {
		var cfg map[string]string
		_ = json.Unmarshal([]byte(ch.cfgJSON), &cfg)
		var secretVal string
		if ch.secretRef.Valid && v != nil && v.IsUnlocked() {
			if b, err := v.DecryptCredential(ctx, ch.secretRef.String); err == nil {
				secretVal = string(b)
			}
		}

		switch ch.channel {
		case "webhook":
			targetURL := cfg["url"]
			if targetURL == "" {
				continue
			}
			body, _ := json.Marshal(map[string]any{
				"event": eventKind, "dedupeKey": dedupeKey, "timestamp": time.Now().UTC().Format(time.RFC3339), "payload": payload,
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
			if err != nil {
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					delivered++
				}
			}

		case "telegram":
			botToken := secretVal
			if botToken == "" {
				botToken = cfg["botToken"]
			}
			chatID := cfg["chatId"]
			apiBase := strings.TrimRight(cfg["apiBase"], "/")
			if apiBase == "" {
				apiBase = "https://api.telegram.org"
			}
			if botToken == "" || chatID == "" {
				continue
			}
			text := fmt.Sprintf("[Duobei %s] %s — %v", eventKind, dedupeKey, payload["message"])
			body, _ := json.Marshal(map[string]string{"chat_id": chatID, "text": text})
			endpoint := fmt.Sprintf("%s/bot%s/sendMessage", apiBase, botToken)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
			if err != nil {
				continue
			}
			req.Header.Set("Content-Type", "application/json")
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					delivered++
				}
			}

		case "email":
			host := cfg["smtpHost"]
			port := cfg["smtpPort"]
			from := cfg["from"]
			to := cfg["to"]
			if host == "" || from == "" || to == "" {
				continue
			}
			if port == "" {
				port = "587"
			}
			var auth smtp.Auth
			if user := cfg["username"]; user != "" && secretVal != "" {
				auth = smtp.PlainAuth("", user, secretVal, host)
			}
			msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: [Duobei] %s (%s)\r\n\r\n%v\r\n", from, to, eventKind, dedupeKey, payload)
			if err := smtp.SendMail(host+":"+port, auth, from, []string{to}, []byte(msg)); err == nil {
				delivered++
			}
		}
	}
	return delivered
}
