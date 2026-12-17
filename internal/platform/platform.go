package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	OSLinux   = "linux"
	OSWindows = "windows"
	OSDarwin  = "darwin"
)

var (
	ErrUnsupportedOS     = errors.New("unsupported platform os")
	ErrInvalidPathFormat = errors.New("invalid path format for target platform")
)

type PathPermission struct {
	Path       string `json:"path"`
	Normalized string `json:"normalized"`
	Exists     bool   `json:"exists"`
	Readable   bool   `json:"readable"`
	Writable   bool   `json:"writable"`
	Revoked    bool   `json:"revoked"`
	Diagnostic string `json:"diagnostic,omitempty"`
}

type ServiceConfig struct {
	Platform     string `json:"platform"`
	Mode         string `json:"mode"` // systemd | windows_service | macos_launch_agent
	ServiceName  string `json:"serviceName"`
	InstallHint  string `json:"installHint"`
	UnitTemplate string `json:"unitTemplate"`
}

type PlatformCapabilities struct {
	OS                    string   `json:"os"`
	DisplayName           string   `json:"displayName"`
	ServiceManager        string   `json:"serviceManager"`
	LongPathsSupported    bool     `json:"longPathsSupported"`
	UnicodeCJKSafe        bool     `json:"unicodeCjkSafe"`
	TraySupported         bool     `json:"traySupported"`
	SleepWakeAware        bool     `json:"sleepWakeAware"`
	ProcessGroupKill      bool     `json:"processGroupKill"`
	DetachedWatchdog      bool     `json:"detachedWatchdog"`
	DockerMaintenanceMode bool     `json:"dockerMaintenanceMode"`
	UnsupportedItems      []string `json:"unsupportedItems"`
}

// Adapter defines the cross-platform abstraction contract (Task 6.01) separating path,
// permission, service launch, process supervision, and device identity storage per OS.
type Adapter interface {
	OS() string
	NormalizePath(raw string) (string, error)
	ToPortableArchivePath(raw string) (string, error)
	CheckPathPermissions(paths []string) []PathPermission
	DeviceIdentityPath(stateDir string) string
	ServiceSpec(binPath, stateDir string) ServiceConfig
	Capabilities() PlatformCapabilities
}

// Current returns the Platform Adapter for runtime.GOOS.
func Current() Adapter {
	a, err := ForOS(runtime.GOOS)
	if err != nil {
		return linuxAdapter{}
	}
	return a
}

// ForOS returns a deterministic Adapter for any supported target OS (enabling cross-platform testing on Linux CI!).
func ForOS(goos string) (Adapter, error) {
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case OSLinux:
		return linuxAdapter{}, nil
	case OSWindows:
		return windowsAdapter{}, nil
	case OSDarwin, "macos":
		return darwinAdapter{}, nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedOS, goos)
	}
}

// Matrix returns the full platform capability & unsupported-item difference table required by Task 6.01.
func Matrix() []PlatformCapabilities {
	return []PlatformCapabilities{
		(linuxAdapter{}).Capabilities(),
		(windowsAdapter{}).Capabilities(),
		(darwinAdapter{}).Capabilities(),
	}
}

// --- Linux Adapter ---

type linuxAdapter struct{}

func (linuxAdapter) OS() string { return OSLinux }

func (linuxAdapter) NormalizePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsRune(p, '\x00') {
		return "", ErrInvalidPathFormat
	}
	return filepath.Clean(p), nil
}

func (linuxAdapter) ToPortableArchivePath(raw string) (string, error) {
	p, err := (linuxAdapter{}).NormalizePath(raw)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(filepath.ToSlash(p), "/"), nil
}

func (linuxAdapter) CheckPathPermissions(paths []string) []PathPermission {
	return probeLocalPaths(paths, OSLinux)
}

func (linuxAdapter) DeviceIdentityPath(stateDir string) string {
	return filepath.Join(stateDir, "device.key")
}

func (linuxAdapter) ServiceSpec(binPath, stateDir string) ServiceConfig {
	return ServiceConfig{
		Platform:    OSLinux,
		Mode:        "systemd",
		ServiceName: "duobei-agent.service",
		InstallHint: "systemctl enable --now duobei-agent",
		UnitTemplate: fmt.Sprintf(`[Unit]
Description=Duobei Backup Agent
After=network-online.target

[Service]
ExecStart=%s agent --state-dir %s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, binPath, stateDir),
	}
}

func (linuxAdapter) Capabilities() PlatformCapabilities {
	return PlatformCapabilities{
		OS:                    OSLinux,
		DisplayName:           "Linux (Server / VPS)",
		ServiceManager:        "systemd",
		LongPathsSupported:    true,
		UnicodeCJKSafe:        true,
		TraySupported:         false,
		SleepWakeAware:        true,
		ProcessGroupKill:      true,
		DetachedWatchdog:      true,
		DockerMaintenanceMode: true,
		UnsupportedItems: []string{
			"desktop_tray_ui (headless server)",
			"macos_tcc_full_disk_access",
		},
	}
}

// --- Windows Adapter (Task 6.02) ---

type windowsAdapter struct{}

func (windowsAdapter) OS() string { return OSWindows }

// NormalizePath normalizes Windows paths (including Unicode/CJK names and >260-char paths via \\?\ prefix).
func (windowsAdapter) NormalizePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsRune(p, '\x00') {
		return "", ErrInvalidPathFormat
	}
	// Preserve or strip \\?\ prefix before cleaning
	p = strings.ReplaceAll(p, "/", `\`)
	hadExtended := strings.HasPrefix(p, `\\?\`)
	body := p
	if hadExtended {
		body = strings.TrimPrefix(p, `\\?\`)
	}
	// Reject traversal segments
	for _, seg := range strings.Split(body, `\`) {
		if seg == ".." {
			return "", fmt.Errorf("%w: path traversal not allowed (%s)", ErrInvalidPathFormat, raw)
		}
	}
	// Collapse duplicate backslashes while keeping UNC \\server\share intact
	isUNC := strings.HasPrefix(body, `\\`)
	cleaned := collapseBackslashes(body)
	if isUNC {
		cleaned = `\\` + strings.TrimPrefix(cleaned, `\`)
	}
	// Automatically add Windows extended-length prefix \\?\ for drive paths >= 248 chars so long CJK/nested paths never fail MAX_PATH!
	if len(cleaned) >= 248 && len(cleaned) >= 3 && cleaned[1] == ':' && cleaned[2] == '\\' {
		return `\\?\` + cleaned, nil
	}
	if hadExtended && len(cleaned) >= 3 && cleaned[1] == ':' {
		return `\\?\` + cleaned, nil
	}
	return cleaned, nil
}

// ToPortableArchivePath converts a Windows drive/extended path (e.g. \\?\C:\文档\测试) into a deterministic
// POSIX-style archive path (C/文档/测试) that restores cleanly across platforms without losing CJK or long segments.
func (windowsAdapter) ToPortableArchivePath(raw string) (string, error) {
	norm, err := (windowsAdapter{}).NormalizePath(raw)
	if err != nil {
		return "", err
	}
	body := strings.TrimPrefix(norm, `\\?\`)
	body = strings.ReplaceAll(body, `\`, "/")
	if len(body) >= 2 && body[1] == ':' {
		drive := strings.ToUpper(body[:1])
		rest := strings.TrimPrefix(body[2:], "/")
		if rest == "" {
			return drive, nil
		}
		return drive + "/" + rest, nil
	}
	return strings.TrimPrefix(body, "/"), nil
}

func (windowsAdapter) CheckPathPermissions(paths []string) []PathPermission {
	return probeLocalPaths(paths, OSWindows)
}

func (windowsAdapter) DeviceIdentityPath(stateDir string) string {
	return filepath.Join(stateDir, "device.key")
}

func (windowsAdapter) ServiceSpec(binPath, stateDir string) ServiceConfig {
	return ServiceConfig{
		Platform:    OSWindows,
		Mode:        "windows_service",
		ServiceName: "DuobeiAgent",
		InstallHint: fmt.Sprintf(`sc.exe create DuobeiAgent binPath= "\"%s\" agent --state-dir \"%s\"" start= auto`, binPath, stateDir),
		UnitTemplate: fmt.Sprintf(`# Windows Service registration (run as Administrator)
sc.exe create DuobeiAgent binPath= "\"%s\" agent --state-dir \"%s\"" start= auto DisplayName= "Duobei Backup Agent"
sc.exe failure DuobeiAgent reset= 86400 actions= restart/5000/restart/15000/restart/60000
sc.exe start DuobeiAgent
`, binPath, stateDir),
	}
}

func (windowsAdapter) Capabilities() PlatformCapabilities {
	return PlatformCapabilities{
		OS:                    OSWindows,
		DisplayName:           "Windows 10/11 / Server Desktop Agent",
		ServiceManager:        "windows_service",
		LongPathsSupported:    true,
		UnicodeCJKSafe:        true,
		TraySupported:         true,
		SleepWakeAware:        true,
		ProcessGroupKill:      true,
		DetachedWatchdog:      false,
		DockerMaintenanceMode: false,
		UnsupportedItems: []string{
			"linux_docker_stop_start_maintenance_window",
			"dev_shm_ephemeral_rclone_mount (uses user-ACL temp dir)",
			"posix_setpgid_watchdog (uses Job Object termination)",
		},
	}
}

// --- macOS Adapter (Task 6.03) ---

type darwinAdapter struct{}

func (darwinAdapter) OS() string { return OSDarwin }

func (darwinAdapter) NormalizePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsRune(p, '\x00') {
		return "", ErrInvalidPathFormat
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~/"))
		}
	}
	clean := filepath.Clean(p)
	if strings.Contains(clean, "..") {
		return "", fmt.Errorf("%w: traversal not allowed", ErrInvalidPathFormat)
	}
	return clean, nil
}

func (darwinAdapter) ToPortableArchivePath(raw string) (string, error) {
	norm, err := (darwinAdapter{}).NormalizePath(raw)
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(filepath.ToSlash(norm), "/"), nil
}

func (darwinAdapter) CheckPathPermissions(paths []string) []PathPermission {
	return probeLocalPaths(paths, OSDarwin)
}

func (darwinAdapter) DeviceIdentityPath(stateDir string) string {
	return filepath.Join(stateDir, "device.key")
}

func (darwinAdapter) ServiceSpec(binPath, stateDir string) ServiceConfig {
	return ServiceConfig{
		Platform:    OSDarwin,
		Mode:        "macos_launch_agent",
		ServiceName: "com.duobei.agent",
		InstallHint: "launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.duobei.agent.plist",
		UnitTemplate: fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.duobei.agent</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>agent</string>
    <string>--state-dir</string>
    <string>%s</string>
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
</dict>
</plist>
`, binPath, stateDir),
	}
}

func (darwinAdapter) Capabilities() PlatformCapabilities {
	return PlatformCapabilities{
		OS:                    OSDarwin,
		DisplayName:           "macOS Desktop Agent (Apple Silicon / Intel)",
		ServiceManager:        "macos_launch_agent",
		LongPathsSupported:    true,
		UnicodeCJKSafe:        true,
		TraySupported:         true,
		SleepWakeAware:        true,
		ProcessGroupKill:      true,
		DetachedWatchdog:      false,
		DockerMaintenanceMode: false,
		UnsupportedItems: []string{
			"linux_docker_stop_start_maintenance_window",
			"dev_shm_ephemeral_rclone_mount (uses 0700 Application Support tmp)",
			"ungranted_tcc_protected_dirs (requires macOS Full Disk Access / folder grant)",
		},
	}
}

// --- shared helpers ---

func collapseBackslashes(s string) string {
	var b strings.Builder
	prev := false
	for _, r := range s {
		if r == '\\' {
			if !prev {
				b.WriteRune(r)
			}
			prev = true
		} else {
			b.WriteRune(r)
			prev = false
		}
	}
	return b.String()
}

func probeLocalPaths(paths []string, targetOS string) []PathPermission {
	out := make([]PathPermission, 0, len(paths))
	for _, raw := range paths {
		pp := PathPermission{
			Path:       raw,
			Normalized: filepath.Clean(raw),
		}
		info, err := os.Stat(raw)
		if err != nil {
			if os.IsPermission(err) {
				pp.Exists = true
				pp.Revoked = true
				if targetOS == OSDarwin {
					pp.Diagnostic = "macOS 目录授权已撤销或缺少“完全磁盘访问权限 (TCC)”"
				} else if targetOS == OSWindows {
					pp.Diagnostic = "Windows ACL 拒绝访问该目录，请检查服务账户权限"
				} else {
					pp.Diagnostic = "目录读权限被拒绝 (EACCES)"
				}
			} else if os.IsNotExist(err) {
				pp.Exists = false
				pp.Diagnostic = "目录不存在或外接卷未挂载"
			} else {
				pp.Diagnostic = err.Error()
			}
			out = append(out, pp)
			continue
		}
		pp.Exists = true
		if info.IsDir() {
			if _, readErr := os.ReadDir(raw); readErr != nil {
				pp.Revoked = true
				if targetOS == OSDarwin {
					pp.Diagnostic = "macOS 目录列举被拒绝：请在系统设置 → 隐私与安全性中重新授予目录权限"
				} else {
					pp.Diagnostic = fmt.Sprintf("目录无法读取: %v", readErr)
				}
			} else {
				pp.Readable = true
			}
		} else {
			f, openErr := os.Open(raw)
			if openErr != nil {
				pp.Revoked = true
				pp.Diagnostic = fmt.Sprintf("文件无法读取: %v", openErr)
			} else {
				_ = f.Close()
				pp.Readable = true
			}
		}
		out = append(out, pp)
	}
	return out
}
