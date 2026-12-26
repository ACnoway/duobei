package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/protocol"
)

type Config struct {
	StateDir        string
	Name            string
	AllowedSources  []string
	AllowedRepos    []string
	AllowedRestores []string
	WorkDir         string
	EnableRestore   bool
	EnableDocker    bool
	EnableScripts   bool
	BinaryPath      string
	ProtectedPaths  []string                 `json:"-"`
	Capture         *protocol.CaptureProfile `json:"capture,omitempty"`
}

func (cfg Config) LocalExclusions() []string {
	return append([]string{cfg.StateDir, cfg.WorkDir, cfg.BinaryPath}, cfg.ProtectedPaths...)
}

type Identity struct {
	DeviceID   string `json:"deviceId"`
	PublicKey  []byte `json:"-"`
	PrivateKey []byte `json:"-"`
	PubB64     string `json:"publicKey"`
	PrivB64    string `json:"privateKey"`
	CreatedAt  int64  `json:"createdAt"`
}

type ToolInfo struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Path      string `json:"path,omitempty"`
}

type Capabilities struct {
	Roles           []string                 `json:"roles"`
	OS              string                   `json:"os"`
	Arch            string                   `json:"arch"`
	Tools           map[string]ToolInfo      `json:"tools"`
	AllowedSources  []string                 `json:"allowedSources"`
	AllowedRepos    []string                 `json:"allowedRepos"`
	AllowedRestores []string                 `json:"allowedRestores"`
	RestoreReceive  bool                     `json:"restoreReceive"`
	WorkDir         string                   `json:"workDir"`
	DockerEnabled   bool                     `json:"dockerEnabled"`
	DockerAvailable bool                     `json:"dockerAvailable"`
	ScriptsEnabled  bool                     `json:"scriptsEnabled"`
	WatchdogReady   bool                     `json:"watchdogReady"`
	ProbedAt        string                   `json:"probedAt"`
	Capture         *protocol.CaptureProfile `json:"capture,omitempty"`
}

// LoadOrCreateIdentity loads a persistent Ed25519 device identity or creates one on first run.
func LoadOrCreateIdentity(stateDir string) (*Identity, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir, "identity.json")
	if raw, err := os.ReadFile(path); err == nil {
		var id Identity
		if err := json.Unmarshal(raw, &id); err != nil {
			return nil, err
		}
		pub, err := base64.StdEncoding.DecodeString(id.PubB64)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, errors.New("corrupt device public key")
		}
		priv, err := base64.StdEncoding.DecodeString(id.PrivB64)
		if err != nil || len(priv) != ed25519.PrivateKeySize {
			return nil, errors.New("corrupt device private key")
		}
		id.PublicKey = pub
		id.PrivateKey = priv
		return &id, nil
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	id := &Identity{
		PublicKey:  pub,
		PrivateKey: priv,
		PubB64:     base64.StdEncoding.EncodeToString(pub),
		PrivB64:    base64.StdEncoding.EncodeToString(priv),
		CreatedAt:  time.Now().UTC().UnixMilli(),
	}
	raw, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return nil, err
	}
	return id, nil
}

// ProbeCapabilities inspects installed tools, allowed directories, and host capabilities.
func ProbeCapabilities(ctx context.Context, cfg Config) Capabilities {
	tools := map[string]ToolInfo{
		"restic":  probeTool(ctx, "restic", "version"),
		"rclone":  probeTool(ctx, "rclone", "version"),
		"sqlite3": probeTool(ctx, "sqlite3", "--version"),
		"docker":  probeTool(ctx, "docker", "--version"),
	}

	dockerAvail := false
	if cfg.EnableDocker && tools["docker"].Available {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		cmd := exec.CommandContext(cctx, "docker", "info", "--format", "{{.ServerVersion}}")
		if err := cmd.Run(); err == nil {
			dockerAvail = true
		}
		cancel()
	}

	binPath := cfg.BinaryPath
	if binPath == "" {
		binPath, _ = os.Executable()
	}
	watchdogReady := binPath != ""
	restores := cfg.restoreRoots()

	return Capabilities{
		Roles:           []string{"source", "storage", "runner"},
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		Tools:           tools,
		AllowedSources:  cleanRoots(cfg.AllowedSources),
		AllowedRepos:    cleanRoots(cfg.AllowedRepos),
		AllowedRestores: restores,
		RestoreReceive:  len(restores) != 0,
		WorkDir:         cfg.WorkDir,
		DockerEnabled:   cfg.EnableDocker,
		DockerAvailable: dockerAvail,
		ScriptsEnabled:  cfg.EnableScripts,
		WatchdogReady:   watchdogReady,
		Capture:         cfg.Capture,
		ProbedAt:        time.Now().UTC().Format(time.RFC3339),
	}
}

func probeTool(ctx context.Context, bin string, arg string) ToolInfo {
	path, err := exec.LookPath(bin)
	if err != nil {
		return ToolInfo{Available: false}
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, path, arg).CombinedOutput()
	if err != nil {
		return ToolInfo{Available: false, Path: path}
	}
	firstLine := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	return ToolInfo{
		Available: true,
		Version:   firstLine,
		Path:      path,
	}
}

// LocalRestoreRoots are the panel's own grants, independent of WSS receive opt-in.
func (cfg Config) LocalRestoreRoots() []string { return cleanRoots(cfg.AllowedRestores) }

func cleanRoots(in []string) []string {
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		out = append(out, filepath.Clean(abs))
	}
	return out
}
