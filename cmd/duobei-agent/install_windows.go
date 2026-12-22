//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// NSIS runs the embedded native binary from its own temporary directory. Neither
// the code nor untrusted form text is passed to a command interpreter or SCM.
func installService() error {
	const name = "DuobeiAgent"
	panel := strings.TrimSuffix(strings.TrimSpace(os.Getenv("DUOBEI_SETUP_PANEL")), "/")
	code := strings.TrimSpace(os.Getenv("DUOBEI_SETUP_CODE"))
	os.Unsetenv("DUOBEI_SETUP_CODE")
	os.Unsetenv("DUOBEI_SETUP_PANEL")
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("Administrator approval is required.")
	}
	parts := regexp.MustCompile(`^https://([a-zA-Z0-9.-]+)(?::([0-9]{1,5}))?$`).FindStringSubmatch(panel)
	if parts == nil || !regexp.MustCompile(`^enr_[a-f0-9]{48}$`).MatchString(code) {
		return errors.New("Check the HTTPS panel address and enrollment code.")
	}
	host := strings.ToLower(strings.TrimSuffix(parts[1], "."))
	port, _ := strconv.Atoi(parts[2])
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasPrefix(host, "127.") || host == "0.0.0.0" || (parts[2] != "" && (port == 0 || port > 65535)) {
		return errors.New("Use a reachable HTTPS server and valid port.")
	}
	// Don't discover or launch third-party tools via an elevated user's PATH.
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	if err := os.Setenv("PATH", system); err != nil {
		return err
	}
	if err := os.Chdir(system); err != nil {
		return err
	}
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return err
	}
	root := filepath.Join(programs, "Duobei Agent")
	bin := filepath.Join(root, "duobei-agent.exe")
	state := filepath.Join(root, "state")
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	// Do not reuse pre-existing files, identities, junctions or services.
	if err := os.Mkdir(root, 0700); err != nil {
		return fmt.Errorf("new installation only: %w", err)
	}
	var service *mgr.Service
	enrolled := false
	defer func() {
		if service != nil {
			if !enrolled {
				_ = service.Delete()
			}
			service.Close()
		}
		if !enrolled {
			// Remove only files created in our new installation directory.
			_ = os.Remove(filepath.Join(state, "identity.json"))
			_ = os.Remove(state)
			_ = os.Remove(bin)
			_ = os.Remove(root)
		}
	}()
	if err := copyAgent(bin); err != nil {
		return err
	}
	if err := os.Mkdir(state, 0700); err != nil {
		return err
	}
	service, err = manager.CreateService(name, bin, mgr.Config{
		DisplayName: "Duobei Backup Agent", StartType: mgr.StartAutomatic,
		ServiceStartName: `NT AUTHORITY\LocalService`, SidType: windows.SERVICE_SID_TYPE_UNRESTRICTED,
	}, "--server", panel, "--state-dir", state, "--enable-scripts=false", "--enable-docker=false",
		"--allowed-sources=", "--allowed-repos=", "--allowed-restores=")
	if err != nil {
		return err
	}
	// Restrict identity and work files to administrators, SYSTEM and this service SID.
	sid, _, _, err := windows.LookupSID("", `NT SERVICE\`+name)
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + sid.String() + ")")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(state, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		return err
	}
	if err := service.SetRecoveryActions([]mgr.RecoveryAction{{Type: mgr.ServiceRestart, Delay: 20 * time.Second}}, 86400); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	_, err = agent.Enroll(ctx, panel, code, agent.Config{StateDir: state, WorkDir: filepath.Join(state, "work"), BinaryPath: bin}, agent.TLSOptions{})
	if err != nil {
		return errors.New("Enrollment failed. Check HTTPS, the certificate and code, then retry.")
	}
	enrolled = true // Never discard an enrolled identity if starting the service fails.
	if err := service.Start(); err != nil {
		return fmt.Errorf("enrolled; start DuobeiAgent in Services: %w", err)
	}
	for i := 0; i < 40; i++ {
		status, err := service.Query()
		if err != nil || status.State == svc.Stopped {
			break
		}
		if status.State == svc.Running {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("Enrolled. Check the DuobeiAgent service in Services before retrying.")
}

func copyAgent(dest string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, src)
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}
