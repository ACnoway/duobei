package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/version"
)

type TLSOptions struct {
	CAFile   string
	CertFile string
	KeyFile  string
}

type TaskExecutor func(ctx context.Context, attemptID string, start protocol.TaskStartPayload, emit func(seq int, msg string)) protocol.TaskResultPayload

type journalEntry struct {
	AttemptID string                      `json:"attemptId"`
	Epoch     int                         `json:"epoch"`
	LastSeq   int                         `json:"lastSeq"`
	State     string                      `json:"state"` // accepted, running, finished
	Result    *protocol.TaskResultPayload `json:"result,omitempty"`
}

func BuildTLSConfig(opts TLSOptions) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.CAFile != "" {
		pem, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid CA PEM")
		}
		cfg.RootCAs = pool
	}
	if opts.CertFile != "" && opts.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client mTLS cert: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// Enroll performs one-time device registration with the Server and persists the assigned nodeId.
func Enroll(ctx context.Context, serverURL, token string, cfg Config, tlsOpts TLSOptions) (*Identity, error) {
	id, err := LoadOrCreateIdentity(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	caps := ProbeCapabilities(ctx, cfg)
	capsBytes, _ := json.Marshal(caps)

	proof := protocol.SignEnrollProof(ed25519.PrivateKey(id.PrivateKey), token)
	name := cfg.Name
	if name == "" {
		name, _ = os.Hostname()
	}
	body, _ := json.Marshal(map[string]any{
		"token":        token,
		"name":         name,
		"publicKey":    id.PubB64,
		"proof":        proof,
		"capabilities": json.RawMessage(capsBytes),
	})

	tlsCfg, err := BuildTLSConfig(tlsOpts)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{
		// Never forward a one-time enrollment code to a redirect destination.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       20 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: tlsCfg},
	}

	endpoint := strings.TrimRight(serverURL, "/") + "/agent/v1/enroll"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out struct {
		NodeID  string `json:"nodeId"`
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	const maxEnrollResponse = 128 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxEnrollResponse+1))
	if err != nil || len(raw) > maxEnrollResponse || json.Unmarshal(raw, &out) != nil {
		return nil, errors.New("invalid enrollment response")
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("enrollment failed (%d %s): %s", resp.StatusCode, out.Code, out.Message)
	}
	if out.NodeID == "" {
		return nil, errors.New("missing node ID in enrollment response")
	}
	id.DeviceID = out.NodeID
	if err := saveIdentity(cfg.StateDir, id); err != nil {
		return nil, err
	}
	return id, nil
}

func saveIdentity(stateDir string, id *Identity) error {
	raw, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, "identity.json"), raw, 0o600)
}

// Client manages the outbound WSS control connection, local attempt journal, lease renewal, and reconciliation.
type Client struct {
	ServerURL string
	Cfg       Config
	TLSOpts   TLSOptions
	Executor  TaskExecutor

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

func NewClient(serverURL string, cfg Config, tlsOpts TLSOptions, executor TaskExecutor) *Client {
	return &Client{
		ServerURL: serverURL,
		Cfg:       cfg,
		TLSOpts:   tlsOpts,
		Executor:  executor,
		cancels:   make(map[string]context.CancelFunc),
	}
}

type reconnectBackoff struct{ base time.Duration }

func (b *reconnectBackoff) ready() { b.base = time.Second }

func (b *reconnectBackoff) next() time.Duration {
	base := max(b.base, time.Second)
	jitter := time.Duration(rand.Int63n(int64(base/2 + 1)))
	b.base = min(base*2, 60*time.Second)
	return min(base+jitter, 60*time.Second)
}

// Run maintains a persistent outbound WSS connection with jittered exponential backoff (1s–60s).
func (c *Client) Run(ctx context.Context) error {
	var backoff reconnectBackoff
	for {
		err := c.connectOnce(ctx, backoff.ready)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		delay := backoff.next()
		log.Printf("[duobei-agent] disconnected (%v); reconnecting in %s", err, delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// connectOnce reports readiness synchronously, before serving control messages.
func (c *Client) connectOnce(ctx context.Context, onReady func()) error {
	id, err := LoadOrCreateIdentity(c.Cfg.StateDir)
	if err != nil {
		return err
	}
	if id.DeviceID == "" {
		return errors.New("agent is not enrolled yet (missing deviceId)")
	}
	wsURL, err := toWSURL(c.ServerURL)
	if err != nil {
		return err
	}
	tlsCfg, err := BuildTLSConfig(c.TLSOpts)
	if err != nil {
		return err
	}
	dialer := websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		TLSClientConfig:  tlsCfg,
	}
	ws, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return err
	}
	defer ws.Close()
	ws.SetReadLimit(128 << 10)

	var writeMu sync.Mutex
	send := func(env protocol.Envelope) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
		return ws.WriteJSON(env)
	}

	// 1. Send hello
	caps := ProbeCapabilities(ctx, c.Cfg)
	capsBytes, _ := json.Marshal(caps)
	helloBytes, _ := json.Marshal(protocol.HelloPayload{
		NodeID:       id.DeviceID,
		PublicKeyB64: id.PubB64,
		Version:      version.Current().Version,
		Capabilities: capsBytes,
	})
	if err := send(protocol.Envelope{
		V: protocol.ProtocolVersion, Type: protocol.TypeHello, MessageID: "hello",
		NodeID: id.DeviceID, Payload: helloBytes,
	}); err != nil {
		return err
	}

	// 2. Receive challenge
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	var chEnv protocol.Envelope
	if err := ws.ReadJSON(&chEnv); err != nil {
		return err
	}
	if chEnv.Type == protocol.TypeError {
		return fmt.Errorf("server rejected hello: %s", string(chEnv.Payload))
	}
	if chEnv.Type != protocol.TypeChallenge {
		return fmt.Errorf("expected challenge, got %s", chEnv.Type)
	}
	var ch protocol.ChallengePayload
	if err := json.Unmarshal(chEnv.Payload, &ch); err != nil {
		return err
	}

	// 3. Sign challenge & send proof
	sig := protocol.SignChallenge(ed25519.PrivateKey(id.PrivateKey), ch.ServerID, id.DeviceID, ch.ConnectionID, ch.Nonce, ch.ExpiresAt)
	proofBytes, _ := json.Marshal(protocol.ProofPayload{
		ConnectionID: ch.ConnectionID,
		Nonce:        ch.Nonce,
		SignatureB64: sig,
	})
	if err := send(protocol.Envelope{
		V: protocol.ProtocolVersion, Type: protocol.TypeProof, MessageID: "proof",
		NodeID: id.DeviceID, Payload: proofBytes,
	}); err != nil {
		return err
	}

	// 4. Expect ready
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	var readyEnv protocol.Envelope
	if err := ws.ReadJSON(&readyEnv); err != nil {
		return err
	}
	if readyEnv.Type != protocol.TypeReady {
		return fmt.Errorf("auth failed (%s): %s", readyEnv.Type, string(readyEnv.Payload))
	}
	var ready protocol.ReadyPayload
	if err := json.Unmarshal(readyEnv.Payload, &ready); err != nil || ready.NodeID != id.DeviceID || ready.ConnectionID != ch.ConnectionID || ready.Generation <= 0 {
		return errors.New("invalid ready message")
	}
	ws.SetReadLimit(4 << 20)
	onReady()

	// 5. Reconcile any unacknowledged local journal entries right after connecting
	if items := c.loadJournalItems(); len(items) > 0 {
		repBytes, _ := json.Marshal(protocol.ReconcileReportPayload{Items: items})
		_ = send(protocol.Envelope{
			V: 1, Type: protocol.TypeReconcileReport, MessageID: "rec",
			NodeID: id.DeviceID, Generation: ready.Generation, Payload: repBytes,
		})
	}

	// 6. Start 15s heartbeat loop
	hbInterval := time.Duration(ready.HeartbeatSec) * time.Second
	if hbInterval <= 0 {
		hbInterval = 15 * time.Second
	}
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	// Close WebSocket immediately on context cancellation so ReadJSON unblocks without waiting for read deadline.
	go func() {
		<-connCtx.Done()
		_ = ws.Close()
	}()
	go func() {
		t := time.NewTicker(hbInterval)
		defer t.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-t.C:
				if err := send(protocol.Envelope{V: 1, Type: protocol.TypeHeartbeat, NodeID: id.DeviceID, Generation: ready.Generation}); err != nil {
					cancelConn()
					return
				}
			}
		}
	}()

	// 7. Read control messages
	for {
		_ = ws.SetReadDeadline(time.Now().Add(90 * time.Second))
		var env protocol.Envelope
		if err := ws.ReadJSON(&env); err != nil {
			return err
		}
		if (env.Type == protocol.TypeTaskOffer || env.Type == protocol.TypeTaskStart) && !validAttemptID(env.AttemptID) {
			return errors.New("invalid task attempt ID")
		}
		switch env.Type {
		case protocol.TypeTaskOffer:
			// Check local journal first: if attempt already accepted/finished, do not re-run!
			if existing, err := c.readJournal(env.AttemptID); err == nil && existing != nil {
				if existing.State == "finished" && existing.Result != nil {
					resBytes, _ := json.Marshal(existing.Result)
					_ = send(protocol.Envelope{
						V: 1, Type: protocol.TypeTaskResult, MessageID: "res-" + env.AttemptID,
						NodeID: id.DeviceID, Generation: ready.Generation, AttemptID: env.AttemptID,
						Epoch: existing.Epoch, Seq: existing.LastSeq, Payload: resBytes,
					})
					continue
				}
			}
			if err := c.writeJournal(journalEntry{AttemptID: env.AttemptID, Epoch: env.Epoch, State: "accepted"}); err != nil {
				return err
			}
			_ = send(protocol.Envelope{
				V: 1, Type: protocol.TypeTaskAccept, MessageID: "acc-" + env.AttemptID,
				NodeID: id.DeviceID, Generation: ready.Generation, AttemptID: env.AttemptID, Epoch: env.Epoch,
			})

		case protocol.TypeTaskStart:
			var start protocol.TaskStartPayload
			if err := json.Unmarshal(env.Payload, &start); err != nil {
				continue
			}
			go c.runTask(connCtx, id.DeviceID, ready.Generation, env.AttemptID, env.Epoch, start, send)

		case protocol.TypeTaskCancel:
			c.mu.Lock()
			if cancel, ok := c.cancels[env.AttemptID]; ok {
				cancel()
			}
			c.mu.Unlock()

		case protocol.TypeAck:
			var ack protocol.AckPayload
			if json.Unmarshal(env.Payload, &ack) == nil {
				if j, err := c.readJournal(env.AttemptID); err == nil && j != nil && j.State == "finished" && ack.AckSeq >= j.LastSeq {
					c.deleteJournal(env.AttemptID)
				}
			}

		case protocol.TypeReconcileResolve:
			var rr protocol.ReconcileResolvePayload
			if json.Unmarshal(env.Payload, &rr) == nil {
				for _, r := range rr.Resolutions {
					if r.Action == "acked" {
						c.deleteJournal(r.AttemptID)
					}
				}
			}
		}
	}
}

func (c *Client) runTask(connCtx context.Context, nodeID string, gen int, attemptID string, epoch int, start protocol.TaskStartPayload, send func(protocol.Envelope) error) {
	taskCtx, cancel := context.WithCancel(context.Background())
	c.mu.Lock()
	c.cancels[attemptID] = cancel
	c.mu.Unlock()
	defer func() {
		cancel()
		c.mu.Lock()
		delete(c.cancels, attemptID)
		c.mu.Unlock()
	}()

	if err := c.writeJournal(journalEntry{AttemptID: attemptID, Epoch: epoch, LastSeq: 0, State: "running"}); err != nil {
		return
	}

	// Lease renewal every 30s while task executes
	leaseDone := make(chan struct{})
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-leaseDone:
				return
			case <-connCtx.Done():
				return
			case <-t.C:
				_ = send(protocol.Envelope{
					V: 1, Type: protocol.TypeLeaseRenew, MessageID: "lease-" + attemptID,
					NodeID: nodeID, Generation: gen, AttemptID: attemptID, Epoch: epoch,
				})
			}
		}
	}()

	lastSeq := 0
	var res protocol.TaskResultPayload
	if c.Executor != nil {
		res = c.Executor(taskCtx, attemptID, start, func(seq int, msg string) {
			lastSeq = seq
			pb, _ := json.Marshal(map[string]any{"message": msg})
			_ = send(protocol.Envelope{
				V: 1, Type: protocol.TypeTaskProgress, MessageID: fmt.Sprintf("prog-%s-%d", attemptID, seq),
				NodeID: nodeID, Generation: gen, AttemptID: attemptID, Epoch: epoch, Seq: seq, Payload: pb,
			})
		})
	} else {
		res = protocol.TaskResultPayload{Outcome: "failed", ExitCode: -1, SafeMessage: "no task executor configured"}
	}
	close(leaseDone)

	lastSeq++
	// Persist result BEFORE sending so if ACK is lost, reconnect reconciles without re-running!
	_ = c.writeJournal(journalEntry{
		AttemptID: attemptID, Epoch: epoch, LastSeq: lastSeq, State: "finished", Result: &res,
	})
	rb, _ := json.Marshal(res)
	_ = send(protocol.Envelope{
		V: 1, Type: protocol.TypeTaskResult, MessageID: fmt.Sprintf("res-%s-%d", attemptID, lastSeq),
		NodeID: nodeID, Generation: gen, AttemptID: attemptID, Epoch: epoch, Seq: lastSeq, Payload: rb,
	})
}

func (c *Client) journalDir() string {
	return filepath.Join(c.Cfg.StateDir, "journal")
}

var attemptIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validAttemptID(id string) bool {
	return attemptIDPattern.MatchString(id) && filepath.IsLocal(id+".json")
}

func (c *Client) journalPath(id string) (string, error) {
	if !validAttemptID(id) {
		return "", errors.New("invalid task attempt ID")
	}
	dir := c.journalDir()
	p := filepath.Join(dir, id+".json")
	if !IsWithin(p, dir) {
		return "", ErrPathNotAllowed
	}
	for _, name := range []string{dir, p} {
		info, err := os.Lstat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if (name == dir && !info.IsDir()) || (name == p && !info.Mode().IsRegular()) {
			return "", ErrPathNotAllowed
		}
	}
	return p, nil
}

func (c *Client) writeJournal(e journalEntry) error {
	p, err := c.journalPath(e.AttemptID)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".journal-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(e), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

func (c *Client) readJournal(attemptID string) (*journalEntry, error) {
	p, err := c.journalPath(attemptID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var e journalEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	if e.AttemptID != attemptID {
		return nil, errors.New("journal attempt ID mismatch")
	}
	return &e, nil
}

func (c *Client) deleteJournal(attemptID string) {
	if p, err := c.journalPath(attemptID); err == nil {
		_ = os.Remove(p)
	}
}

func (c *Client) loadJournalItems() []protocol.ReconcileItem {
	matches, err := os.ReadDir(c.journalDir())
	if err != nil {
		return nil
	}
	items := make([]protocol.ReconcileItem, 0, len(matches))
	for _, m := range matches {
		id, ok := strings.CutSuffix(m.Name(), ".json")
		if !ok {
			continue
		}
		if e, err := c.readJournal(id); err == nil {
			items = append(items, protocol.ReconcileItem{
				AttemptID: e.AttemptID, Epoch: e.Epoch, LastSeq: e.LastSeq, State: e.State, Result: e.Result,
			})
		}
	}
	return items
}

func toWSURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported server URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/agent/v1/connect"
	return u.String(), nil
}
