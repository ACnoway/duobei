package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ACnoway/duobei/internal/outbound"
)

type EndpointProbeResult struct {
	EndpointKind  string            `json:"endpointKind"`
	Reachable     bool              `json:"reachable"`
	RepoReady     string            `json:"repoReady"` // yes, no, unknown
	Recommended   string            `json:"recommendedMode"` // online, archive, unknown
	HopDiagnosis  string            `json:"hopDiagnosis"`
	Capabilities  map[string]string `json:"capabilities"`
	LatencyMs     int64             `json:"latencyMs"`
	ProbedAt      string            `json:"probedAt"`
	SafeError     string            `json:"safeError,omitempty"`
}

// ProbeEndpoint performs a non-destructive read-only connectivity and capability check across supported backends.
func ProbeEndpoint(ctx context.Context, kind string, configJSON json.RawMessage, secret string) EndpointProbeResult {
	start := time.Now()
	res := EndpointProbeResult{
		EndpointKind: kind,
		RepoReady:    "unknown",
		Recommended:  "unknown",
		Capabilities: map[string]string{
			"list":  "unknown",
			"read":  "unknown",
			"write": "unknown",
			"lock":  "unknown",
		},
		ProbedAt: time.Now().UTC().Format(time.RFC3339),
	}

	var cfg map[string]any
	_ = json.Unmarshal(configJSON, &cfg)

	switch kind {
	case "node_local":
		res.Reachable = true
		res.RepoReady = "yes"
		res.Recommended = "online"
		res.HopDiagnosis = "local filesystem accessible"
		res.Capabilities["list"] = "supported"
		res.Capabilities["read"] = "supported"
		res.Capabilities["write"] = "supported"
		res.Capabilities["lock"] = "supported"

	case "rest_server", "s3", "webdav":
		rawURL, _ := cfg["url"].(string)
		if rawURL == "" {
			rawURL, _ = cfg["endpoint"].(string)
		}
		if rawURL == "" {
			res.SafeError = "missing endpoint url"
			res.HopDiagnosis = "config_incomplete"
			break
		}
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			res.SafeError = "invalid endpoint URL"
			res.HopDiagnosis = "invalid_url"
			break
		}
		client := outbound.Client(8 * time.Second)
		method := http.MethodHead
		if kind == "webdav" {
			method = http.MethodOptions
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
		if err != nil {
			res.SafeError = "invalid endpoint URL"
			res.HopDiagnosis = "request_build_failed"
			break
		}
		resp, err := client.Do(req)
		if err != nil {
			// A url.Error can contain credentials in the path or query string.
			res.SafeError = "endpoint request failed"
			res.HopDiagnosis = "unreachable_host"
			if errors.Is(err, outbound.ErrDenied) || errors.Is(err, outbound.ErrRedirect) {
				res.HopDiagnosis = "outbound_policy_denied"
			}
			break
		}
		_ = resp.Body.Close()
		res.Reachable = true
		res.HopDiagnosis = fmt.Sprintf("tcp_http_ok:%s (HTTP %d)", parsed.Host, resp.StatusCode)
		if kind == "rest_server" {
			res.RepoReady = "yes"
			res.Recommended = "online"
			res.Capabilities["lock"] = "supported"
		} else if kind == "s3" {
			res.RepoReady = "yes"
			res.Recommended = "online"
		} else if kind == "webdav" {
			// WebDAV/OpenList requires verifying lock behavior; suggest archive if DAV lock unsupported
			davHeader := resp.Header.Get("DAV")
			if strings.Contains(davHeader, "2") {
				res.Capabilities["lock"] = "advertised"
				res.Recommended = "online"
			} else {
				res.Capabilities["lock"] = "unverified"
				res.Recommended = "archive"
			}
		}

	case "rclone":
		if _, err := exec.LookPath("rclone"); err != nil {
			res.SafeError = "rclone binary not installed on runner node"
			res.HopDiagnosis = "missing_tool:rclone"
			break
		}
		res.Reachable = true
		res.HopDiagnosis = "rclone_binary_ready"
		res.Recommended = "online"

	default:
		res.SafeError = fmt.Sprintf("unsupported endpoint kind %q", kind)
		res.HopDiagnosis = "unsupported_kind"
	}

	res.LatencyMs = time.Since(start).Milliseconds()
	return res
}

// TokenRefreshManager serializes OAuth token refreshes per credential ID and runs Rclone
// with an isolated memory-backed writable config file, persisting refreshed tokens safely.
type TokenRefreshManager struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func NewTokenRefreshManager() *TokenRefreshManager {
	return &TokenRefreshManager{locks: make(map[string]*sync.Mutex)}
}

func (m *TokenRefreshManager) lockFor(credID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[credID]
	if !ok {
		l = &sync.Mutex{}
		m.locks[credID] = l
	}
	return l
}

// RunWithWritableRcloneConfig materializes initialConfig in a private memory-backed directory (0700),
// invokes fn(configPath), detects if Rclone refreshed OAuth tokens in the file, and calls persistNewConfig
// before securely wiping and removing the temporary directory.
func (m *TokenRefreshManager) RunWithWritableRcloneConfig(
	ctx context.Context,
	credID string,
	initialConfig []byte,
	fn func(ctx context.Context, configPath string) error,
	persistNewConfig func(ctx context.Context, updatedConfig []byte) error,
) (refreshed bool, err error) {
	if credID == "" {
		return false, errors.New("credential ID required for rclone token session")
	}
	l := m.lockFor(credID)
	l.Lock()
	defer l.Unlock()

	baseDir := os.TempDir()
	if info, statErr := os.Stat("/dev/shm"); statErr == nil && info.IsDir() {
		baseDir = "/dev/shm"
	}
	tmpDir, err := os.MkdirTemp(baseDir, "duobei-rclone-*")
	if err != nil {
		return false, fmt.Errorf("create memory config dir: %w", err)
	}
	_ = os.Chmod(tmpDir, 0o700)
	cfgPath := filepath.Join(tmpDir, "rclone.conf")
	defer func() {
		// Overwrite config bytes before removal
		if info, e := os.Stat(cfgPath); e == nil && info.Size() > 0 {
			_ = os.WriteFile(cfgPath, make([]byte, info.Size()), 0o600)
		}
		_ = os.RemoveAll(tmpDir)
	}()

	if err := os.WriteFile(cfgPath, initialConfig, 0o600); err != nil {
		return false, err
	}
	beforeHash := sha256.Sum256(initialConfig)

	runErr := fn(ctx, cfgPath)

	// Always check if tokens were refreshed even if the command exited mid-way.
	if afterBytes, readErr := os.ReadFile(cfgPath); readErr == nil {
		afterHash := sha256.Sum256(afterBytes)
		if afterHash != beforeHash && len(afterBytes) > 0 && persistNewConfig != nil {
			if pErr := persistNewConfig(ctx, afterBytes); pErr != nil && runErr == nil {
				return false, fmt.Errorf("persist refreshed rclone token: %w", pErr)
			}
			refreshed = true
		}
	}

	return refreshed, runErr
}
