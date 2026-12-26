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
	AttemptID  string                      `json:"attemptId"`
	Epoch      int                         `json:"epoch"`
	LastSeq    int                         `json:"lastSeq"`
	NodeID     string                      `json:"nodeId,omitempty"`
	Generation int                         `json:"generation,omitempty"`
	State      string                      `json:"state"` // running, finished, acked
	Result     *protocol.TaskResultPayload `json:"result,omitempty"`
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
	caps := ProbeCapabilities(ctx, cfg.withTLSPaths(tlsOpts))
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

// Client manages the outbound WSS control connection, local capture journal and reconciliation.
type Client struct {
	ServerURL string
	Cfg       Config
	TLSOpts   TLSOptions
	Executor  TaskExecutor
}

func NewClient(serverURL string, cfg Config, tlsOpts TLSOptions, executor TaskExecutor) *Client {
	return &Client{
		ServerURL: serverURL,
		Cfg:       cfg,
		TLSOpts:   tlsOpts,
		Executor:  executor,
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
		_ = c.connectOnce(ctx, backoff.ready)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		delay := backoff.next()
		// Remote close reasons, payloads and local filesystem errors may contain private data.
		log.Printf("[duobei-agent] disconnected; reconnecting in %s", delay)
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
	caps := ProbeCapabilities(ctx, c.Cfg.withTLSPaths(c.TLSOpts))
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
	if chEnv.Type != protocol.TypeChallenge {
		return errors.New("server did not issue a challenge")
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
		return errors.New("agent authentication failed")
	}
	var ready protocol.ReadyPayload
	if err := json.Unmarshal(readyEnv.Payload, &ready); err != nil || ready.NodeID != id.DeviceID || ready.ConnectionID != ch.ConnectionID || ready.Generation <= 0 ||
		(readyEnv.NodeID != "" && readyEnv.NodeID != ready.NodeID) || (readyEnv.Generation != 0 && readyEnv.Generation != ready.Generation) {
		return errors.New("invalid ready message")
	}
	ws.SetReadLimit(4 << 20)
	onReady()

	s := newTaskSession(ctx, c, ready, send)
	defer s.close()
	context.AfterFunc(s.ctx, func() { _ = ws.Close() })
	incoming := make(chan protocol.Envelope)
	s.workers.Go(func() {
		defer s.cancel()
		for {
			_ = ws.SetReadDeadline(time.Now().Add(90 * time.Second))
			var env protocol.Envelope
			if ws.ReadJSON(&env) != nil {
				return
			}
			select {
			case incoming <- env:
			case <-s.ctx.Done():
				return
			}
		}
	})
	return s.serve(incoming)
}

// Only serve mutates session state. Accepted offers are short-lived capabilities,
// never durable authorizations. A worker owns its running file until it publishes
// a durable result; shutdown joins every worker before the next journal scan.
type taskSession struct {
	ctx       context.Context
	cancel    context.CancelFunc
	workers   sync.WaitGroup
	client    *Client
	ready     protocol.ReadyPayload
	write     func(protocol.Envelope) error
	accepted  map[string]acceptedOffer
	running   map[string]context.CancelFunc
	finished  map[string]journalEntry
	reported  map[string]int
	completed chan journalEntry
	restores  chan protocol.Envelope // lazily started, single owner of staged bytes
}

type acceptedOffer struct {
	target  string
	expires time.Time
}

func newTaskSession(ctx context.Context, c *Client, ready protocol.ReadyPayload, write func(protocol.Envelope) error) *taskSession {
	ctx, cancel := context.WithCancel(ctx)
	return &taskSession{ctx: ctx, cancel: cancel, client: c, ready: ready, write: write,
		accepted: make(map[string]acceptedOffer), running: make(map[string]context.CancelFunc),
		finished: make(map[string]journalEntry), reported: make(map[string]int), completed: make(chan journalEntry)}
}

func (s *taskSession) close() {
	s.cancel()
	s.workers.Wait()
}

func (s *taskSession) send(env protocol.Envelope) {
	if s.ctx.Err() != nil {
		return
	}
	env.V, env.NodeID, env.Generation = protocol.ProtocolVersion, s.ready.NodeID, s.ready.Generation
	if env.AttemptID != "" {
		env.Epoch = 1
	}
	if s.write(env) != nil {
		s.cancel()
	}
}

func captureAttempt(id string) bool {
	return strings.HasPrefix(id, "rc_") && len(id) > len("rc_") && validAttemptID(id)
}

func (s *taskSession) serve(incoming <-chan protocol.Envelope) error {
	var held []protocol.ReconcileItem
	for _, e := range s.client.loadJournalItems() {
		if !captureAttempt(e.AttemptID) || e.NodeID != s.ready.NodeID || e.Generation != s.ready.Generation || e.Epoch != 1 {
			continue
		}
		if e.State == "finished" && e.Result != nil && e.LastSeq > 0 {
			s.finished[e.AttemptID] = e
		} else {
			// No executor survived restart. Never claim a lease for a stale running file.
			held = append(held, protocol.ReconcileItem{AttemptID: e.AttemptID, Epoch: e.Epoch, State: "unknown_hold"})
		}
	}
	s.report(held)
	interval := time.Duration(s.ready.HeartbeatSec) * time.Second
	if interval <= 0 || interval > 30*time.Second {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case env, ok := <-incoming:
			if !ok {
				return io.EOF
			}
			s.handle(env)
		case e := <-s.completed:
			delete(s.running, e.AttemptID)
			s.finished[e.AttemptID] = e
			raw, _ := json.Marshal(e.Result)
			s.send(protocol.Envelope{Type: protocol.TypeTaskResult, AttemptID: e.AttemptID, Seq: e.LastSeq,
				MessageID: fmt.Sprintf("res-%s-%d", e.AttemptID, e.LastSeq), Payload: raw})
		case now := <-t.C:
			s.send(protocol.Envelope{Type: protocol.TypeHeartbeat})
			for id, a := range s.accepted {
				if !now.Before(a.expires) {
					delete(s.accepted, id)
				}
			}
			s.report(nil) // A lost result or ACK need not wait for a disconnect.
		}
	}
}

func (s *taskSession) report(items []protocol.ReconcileItem) {
	for id, e := range s.finished {
		s.reported[id] = e.LastSeq
		items = append(items, protocol.ReconcileItem{AttemptID: id, Epoch: e.Epoch, LastSeq: e.LastSeq, State: e.State, Result: e.Result})
	}
	for len(items) > 0 {
		n := min(128, len(items))
		raw, _ := json.Marshal(protocol.ReconcileReportPayload{Items: items[:n]})
		s.send(protocol.Envelope{Type: protocol.TypeReconcileReport, MessageID: "rec", Payload: raw})
		items = items[n:]
	}
}

func (s *taskSession) ack(id string, seq int) {
	e, ok := s.finished[id]
	if !ok || seq <= 0 || seq != e.LastSeq {
		return
	}
	j, err := s.client.readJournal(id)
	if err != nil || j.State != "finished" || j.Result == nil || j.LastSeq != seq || j.Epoch != 1 || j.NodeID != s.ready.NodeID || j.Generation != s.ready.Generation {
		return
	}
	// Replace the result atomically with a permanent, payload-free replay guard.
	if s.client.writeJournal(journalEntry{AttemptID: id, State: "acked"}) == nil {
		delete(s.finished, id)
		delete(s.reported, id)
	}
}

func strictPayload(raw json.RawMessage, dst any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return json.Valid(raw) && d.Decode(dst) == nil
}

func (s *taskSession) authorized(target string) bool {
	p := s.client.Cfg.Capture
	return s.client.Executor != nil && p != nil && p.Source != "" && p.Repo != "" && p.NativeID != "" && target == p.NativeID
}

func (s *taskSession) handle(env protocol.Envelope) {
	if s.ctx.Err() != nil || env.V != protocol.ProtocolVersion || env.NodeID != s.ready.NodeID || env.Generation != s.ready.Generation {
		return
	}
	if env.Type == protocol.TypeRestoreCommand {
		s.queueRestore(env)
		return
	}
	if env.Type == protocol.TypeReconcileResolve {
		var rr protocol.ReconcileResolvePayload
		if (env.Epoch == 0 || env.Epoch == 1) && json.Unmarshal(env.Payload, &rr) == nil {
			for _, r := range rr.Resolutions {
				if r.Action == "acked" && r.AckSeq == s.reported[r.AttemptID] {
					s.ack(r.AttemptID, r.AckSeq)
				}
			}
		}
		return
	}
	id := env.AttemptID
	if env.Epoch != 1 || !validAttemptID(id) {
		return
	}
	switch env.Type {
	case protocol.TypeTaskOffer:
		var offer protocol.TaskOfferPayload
		_, pending := s.accepted[id]
		_, finished := s.finished[id]
		if captureAttempt(id) && !pending && !finished && len(s.accepted) == 0 && len(s.running) == 0 &&
			strictPayload(env.Payload, &offer) && offer.Op == protocol.CaptureOp && s.authorized(offer.TargetID) {
			if _, err := s.client.readJournal(id); os.IsNotExist(err) {
				s.send(protocol.Envelope{Type: protocol.TypeTaskAccept, MessageID: "acc-" + id, AttemptID: id})
				s.accepted[id] = acceptedOffer{target: offer.TargetID, expires: time.Now().Add(time.Minute)}
				return
			}
		}
		s.send(protocol.Envelope{Type: protocol.TypeTaskReject, MessageID: "reject-" + id, AttemptID: id})
	case protocol.TypeTaskStart:
		a, ok := s.accepted[id]
		delete(s.accepted, id)
		// This wire shape admits only a string spec; even an empty secrets field is invalid.
		var start struct {
			Op   string `json:"op"`
			Spec string `json:"spec"`
		}
		if !ok || !time.Now().Before(a.expires) || !strictPayload(env.Payload, &start) || start.Op != protocol.CaptureOp || start.Spec != a.target || !s.authorized(a.target) {
			return
		}
		e := journalEntry{AttemptID: id, Epoch: 1, NodeID: s.ready.NodeID, Generation: s.ready.Generation, State: "running"}
		if err := s.client.claimRunning(e); err != nil {
			s.cancel()
			return
		}
		ctx, cancel := context.WithCancel(s.ctx)
		s.running[id] = cancel
		spec, _ := json.Marshal(a.target)
		s.workers.Go(func() {
			defer cancel()
			s.execute(ctx, e, protocol.TaskStartPayload{Op: protocol.CaptureOp, Spec: spec})
		})
	case protocol.TypeTaskCancel:
		delete(s.accepted, id)
		if cancel := s.running[id]; cancel != nil {
			cancel()
		}
	case protocol.TypeAck:
		var ack protocol.AckPayload
		if json.Unmarshal(env.Payload, &ack) == nil && (env.Seq == 0 || env.Seq == ack.AckSeq) {
			s.ack(id, ack.AckSeq)
		}
	}
}

func (s *taskSession) execute(ctx context.Context, e journalEntry, start protocol.TaskStartPayload) {
	var mu sync.Mutex
	res := s.client.Executor(ctx, e.AttemptID, start, func(seq int, _ string) {
		mu.Lock()
		defer mu.Unlock()
		if seq != 1 || e.LastSeq != 0 || e.State != "running" || ctx.Err() != nil {
			return
		}
		e.LastSeq = seq
		// Do not forward raw tool output (local paths, command lines, credentials).
		s.send(protocol.Envelope{Type: protocol.TypeTaskProgress, AttemptID: e.AttemptID, Seq: seq,
			MessageID: fmt.Sprintf("prog-%s-%d", e.AttemptID, seq), Payload: json.RawMessage(`{"message":"capture running"}`)})
	})
	mu.Lock()
	e.LastSeq++
	res.Data, res.SafeMessage, res.RetryClass = nil, "", "" // capture has no free-form data channel
	e.State, e.Result = "finished", &res
	mu.Unlock()
	if err := s.client.writeJournal(e); err != nil {
		s.cancel() // leave the running guard in place; no unpersisted result
		return
	}
	select {
	case s.completed <- e:
	case <-s.ctx.Done():
	}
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

// Exclusively create the guard before launching an executor. Never replace an
// earlier attempt (including corrupt or partially written guards) on start.
func (c *Client) claimRunning(e journalEntry) error {
	p, err := c.journalPath(e.AttemptID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return syncJournal(f, e)
}

func syncJournal(f *os.File, e journalEntry) error {
	return errors.Join(json.NewEncoder(f).Encode(e), f.Sync(), f.Close())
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
	if err := syncJournal(f, e); err != nil {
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

func (c *Client) loadJournalItems() []journalEntry {
	matches, err := os.ReadDir(c.journalDir())
	if err != nil {
		return nil
	}
	var items []journalEntry
	for _, m := range matches {
		id, ok := strings.CutSuffix(m.Name(), ".json")
		if !ok {
			continue
		}
		e, err := c.readJournal(id)
		if err != nil || e.State == "acked" {
			continue
		}
		if e.State == "accepted" {
			// Legacy offers never authorized a start on this connection.
			c.deleteJournal(id)
			continue
		}
		if e.State != "finished" {
			e.State, e.Result = "unknown_hold", nil
		}
		items = append(items, *e)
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
