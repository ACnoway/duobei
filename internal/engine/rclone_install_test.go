package engine

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRcloneInstallerPath(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	var disabled *RcloneInstaller
	if disabled.Path() != "" || disabled.CanInstall() || (&RcloneInstaller{Dir: "relative"}).CanInstall() {
		t.Fatal("unexpected fallback or installation outside a private absolute directory")
	}
	i := &RcloneInstaller{Dir: t.TempDir()}
	if i.Path() != "" {
		t.Fatal("found a nonexistent private binary")
	}
	if i.CanInstall() {
		local := filepath.Join(i.Dir, rcloneExe(rcloneArchive))
		if err := os.WriteFile(local, []byte("local"), 0700); err != nil {
			t.Fatal(err)
		}
		if got := i.Path(); got != local {
			t.Fatalf("private binary: %q", got)
		}
	}
	system := filepath.Join(bin, rcloneExe("rclone"))
	if err := os.WriteFile(system, []byte("system"), 0700); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(i.Path(), system) || !strings.EqualFold(disabled.Path(), system) {
		t.Fatal("system rclone must take precedence, including on a nil receiver")
	}
}

func rcloneTestZip(t *testing.T, body string, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, name := range names {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestRcloneInstallZip(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	i := &RcloneInstaller{Dir: filepath.Join(t.TempDir(), "private")}
	if !i.CanInstall() {
		t.Skip("unsupported platform")
	}
	name := "rclone-" + rcloneVersion + "-" + rclonePlatform + "/" + rcloneExe("rclone")
	program := "#!/bin/sh\n[ \"$1\" = version ] || exit 1\necho 'rclone " + rcloneVersion + "'\n"
	valid := rcloneTestZip(t, program, "other/rclone", name, "readme.txt")
	for _, tc := range []struct {
		label string
		data  []byte
	}{
		{"checksum", valid},
		{"wrong path", rcloneTestZip(t, program, "other/"+name)},
		{"duplicate", rcloneTestZip(t, program, name, name)},
		{"wrong version", rcloneTestZip(t, "#!/bin/sh\necho 'rclone v0'\n", name)},
	} {
		t.Run(tc.label, func(t *testing.T) {
			digest := fmt.Sprintf("%x", sha256.Sum256(tc.data))
			if tc.label == "checksum" {
				digest = strings.Repeat("0", 64)
			}
			err := i.installZip(t.Context(), bytes.NewReader(tc.data), digest)
			if err == nil || strings.Contains(err.Error(), i.Dir) {
				t.Fatalf("expected sanitized failure, got %v", err)
			}
			if files, err := os.ReadDir(i.Dir); err != nil || len(files) != 0 {
				t.Fatalf("incomplete cleanup: %v, %v", files, err)
			}
		})
	}
	if runtime.GOOS == "windows" {
		return // A shell script is not a Windows executable.
	}
	if err := i.installZip(t.Context(), bytes.NewReader(valid), fmt.Sprintf("%x", sha256.Sum256(valid))); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(i.Dir)
	if err != nil || len(files) != 1 || i.Path() != filepath.Join(i.Dir, files[0].Name()) {
		t.Fatalf("expected only the published binary: %v, %v", files, err)
	}
	if info, err := os.Stat(i.Path()); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("private permissions: %v, %v", info, err)
	}
}

func TestRcloneInstallLive(t *testing.T) {
	if os.Getenv("DUOBEI_TEST_RCLONE_INSTALL") != "1" {
		t.Skip("set DUOBEI_TEST_RCLONE_INSTALL=1 to download rclone")
	}
	restic, lookupErr := exec.LookPath("restic")
	t.Setenv("PATH", t.TempDir())
	i := &RcloneInstaller{Dir: t.TempDir()}
	if err := i.Install(t.Context()); err != nil {
		t.Fatal(err)
	}
	path := i.Path()
	if filepath.Dir(path) != i.Dir {
		t.Fatalf("expected private installation, got %q", path)
	}
	out, err := exec.CommandContext(t.Context(), path, "version").Output()
	if err != nil || !strings.HasPrefix(string(out), "rclone "+rcloneVersion) {
		t.Fatalf("version: %q, %v", out, err)
	}
	if lookupErr == nil {
		// Real Restic must find the private binary even with an empty PATH.
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "repos"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("RCLONE_CONFIG", os.DevNull)
		t.Setenv("RCLONE_CONFIG_FIXTURE_TYPE", "alias")
		t.Setenv("RCLONE_CONFIG_FIXTURE_REMOTE", dir)
		r := ResticEngine{Binary: restic, Rclone: i, RcloneRoots: []string{"fixture:repos"}}
		if _, err := r.InitManaged(t.Context(), "rclone:fixture:repos/site", "test-only", t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
}
