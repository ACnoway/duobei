package engine

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/ACnoway/duobei/internal/outbound"
)

const (
	rcloneVersion     = "v1.76.1"
	rcloneArchive     = "rclone-" + rcloneVersion + "-" + runtime.GOOS + "-" + runtime.GOARCH
	rcloneZipLimit    = 64 << 20
	rcloneBinaryLimit = 256 << 20
)

// Pinned from https://downloads.rclone.org/v1.76.1/SHA256SUMS (ZIP, not executable).
var rcloneZipSHA256 = map[string]string{
	"linux-amd64":   "76e009a1d5d9325eeec3f9e0f6140c48f7b06a8cc66cec4d8ce8f1024ffa6c31",
	"linux-arm64":   "3eef4b7ed3f71f9d8c37ab63939caafb35f61441819bb91c53b4ce5c1181c698",
	"osx-amd64":     "e87e6578a46f1f4fc6c47f06cc998b738c6ef4499ead8409f1a85fef63386213",
	"osx-arm64":     "f8a11796fca19cf93e8f2ea9975c63ce976b48975af3f3ccf734441479eac292",
	"windows-amd64": "dd427474e0cdb8bf1461c742340c893f153ec7bede92e5c1c80659248ec1dfa8",
	"windows-arm64": "66b5f01604aa913284689a6b0c1111523c4d8317d47650232cf995a9fe50f805",
}

var rclonePlatform = strings.Replace(runtime.GOOS, "darwin", "osx", 1) + "-" + runtime.GOARCH

func rcloneExe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

type RcloneInstaller struct {
	Dir string // Dedicated absolute directory under the private data root.
	mu  sync.Mutex
}

func (i *RcloneInstaller) CanInstall() bool {
	return i != nil && filepath.IsAbs(i.Dir) && rcloneZipSHA256[rclonePlatform] != ""
}

func (i *RcloneInstaller) Path() string {
	if path, err := exec.LookPath("rclone"); err == nil {
		return path
	}
	if !i.CanInstall() {
		return ""
	}
	path := filepath.Join(i.Dir, rcloneExe(rcloneArchive))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || (runtime.GOOS != "windows" && info.Mode()&0100 == 0) {
		return ""
	}
	return path
}

func (i *RcloneInstaller) Install(ctx context.Context) error {
	if !i.CanInstall() {
		return errors.New("当前环境不支持安装 Rclone")
	}
	if !i.mu.TryLock() {
		return errors.New("Rclone 正在安装中")
	}
	defer i.mu.Unlock()
	if i.Path() != "" {
		return nil
	}
	url := "https://downloads.rclone.org/" + rcloneVersion + "/rclone-" + rcloneVersion + "-" + rclonePlatform + ".zip"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errors.New("无法创建 Rclone 下载请求")
	}
	// outbound also rejects all 3xx responses before following redirects.
	resp, err := outbound.Client(30 * time.Second).Do(req)
	if err != nil {
		return errors.New("Rclone 下载失败")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > rcloneZipLimit {
		return errors.New("Rclone 下载响应异常")
	}
	return i.installZip(ctx, resp.Body, rcloneZipSHA256[rclonePlatform])
}

func (i *RcloneInstaller) installZip(ctx context.Context, src io.Reader, digest string) error {
	if os.MkdirAll(i.Dir, 0700) != nil {
		return errors.New("无法创建 Rclone 安装目录")
	}
	work, err := os.MkdirTemp(i.Dir, ".install-*")
	if err != nil {
		return errors.New("无法创建 Rclone 临时目录")
	}
	defer os.RemoveAll(work)
	archive, err := os.CreateTemp(work, "*.zip")
	if err != nil {
		return errors.New("无法保存 Rclone 安装包")
	}
	defer archive.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(archive, h), io.LimitReader(src, rcloneZipLimit+1))
	if err != nil || n > rcloneZipLimit || hex.EncodeToString(h.Sum(nil)) != digest {
		return errors.New("Rclone 安装包下载或校验失败")
	}
	staged := filepath.Join(work, rcloneExe("rclone"))
	if err := extractRclone(archive, n, staged); err != nil {
		return errors.New("Rclone 安装包解压失败")
	}
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(check, staged, "version").Output()
	line, _, _ := strings.Cut(string(out), "\n")
	if err != nil || strings.TrimSpace(line) != "rclone "+rcloneVersion {
		return errors.New("Rclone 版本验证失败")
	}
	if ctx.Err() != nil || os.Rename(staged, filepath.Join(i.Dir, rcloneExe(rcloneArchive))) != nil {
		return errors.New("Rclone 安装未完成")
	}
	return nil
}

func extractRclone(src io.ReaderAt, size int64, dest string) error {
	z, err := zip.NewReader(src, size)
	if err != nil {
		return err
	}
	name := "rclone-" + rcloneVersion + "-" + rclonePlatform + "/" + rcloneExe("rclone")
	var target *zip.File
	for _, f := range z.File {
		if f.Name == name {
			if target != nil || !f.Mode().IsRegular() || f.UncompressedSize64 > rcloneBinaryLimit {
				return errors.New("invalid rclone entry")
			}
			target = f
		}
	}
	if target == nil {
		return errors.New("missing rclone entry")
	}
	r, err := target.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, rcloneBinaryLimit+1))
	closeErr := f.Close()
	if err != nil || n == 0 || n > rcloneBinaryLimit {
		return errors.New("invalid rclone binary")
	}
	return closeErr
}
