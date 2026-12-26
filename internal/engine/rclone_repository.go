package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
)

const rclonePrefix = "rclone:"

var (
	remoteName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]+$`)
	remotePart = regexp.MustCompile(`^[\pL\pN_-][\pL\pN_. -]*$`)
)

func validRemotePart(part string) bool {
	return remotePart.MatchString(part) && !strings.HasSuffix(part, " ") && !strings.HasSuffix(part, ".")
}

// Both preconfigured and panel-authorized remotes require a dedicated prefix.
func ValidateRcloneRoots(roots []string) error {
	for i, root := range roots {
		name, dir, ok := strings.Cut(root, ":")
		if !ok || !remoteName.MatchString(name) {
			return fmt.Errorf("invalid rclone root %d: expected remote:folder", i+1)
		}
		for _, part := range strings.Split(dir, "/") {
			if !validRemotePart(part) {
				return fmt.Errorf("invalid folder in rclone root %d", i+1)
			}
		}
		for _, prev := range roots[:i] {
			a, b := strings.ToLower(root)+"/", strings.ToLower(prev)+"/"
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				return errors.New("rclone roots must not overlap")
			}
		}
	}
	return nil
}

func IsRclone(locator string) bool { return strings.HasPrefix(locator, rclonePrefix) }

// Recheck on reads as well as writes: the service may have restarted with a
// narrower allowlist since this locator was registered in SQLite.
func (r *ResticEngine) CheckRemote(locator string) error {
	if !IsRclone(locator) {
		return nil
	}
	target := strings.TrimPrefix(locator, rclonePrefix)
	if i := strings.LastIndexByte(target, '/'); i > 0 && validRemotePart(target[i+1:]) {
		_, managed := r.cloudRef(target[:i])
		if managed || slices.Contains(r.RcloneRoots, target[:i]) {
			return nil
		}
	}
	return agent.ErrPathNotAllowed
}

// Check the parent even when the target is absent. A missing drive or an
// unreadable listing is never an invitation to initialize a repository.
func (r *ResticEngine) checkRemoteEmpty(ctx context.Context, locator string) error {
	target := strings.TrimPrefix(locator, rclonePrefix)
	parent := target[:strings.LastIndexByte(target, '/')]
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	env, err := r.cloudEnv(ctx, parent, os.Environ())
	if err != nil {
		return err
	}
	list := func(dir string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, r.Rclone.Path(), "lsf", "--max-depth", "1", "--", dir)
		cmd.Env = env
		return cmd
	}
	if err := list(parent).Run(); err != nil {
		return errors.New("无法读取网盘根目录，请检查 Rclone 授权和目录是否存在")
	}
	var contents listingCheck
	cmd := list(target)
	cmd.Stdout = &contents
	err = cmd.Run()
	if contents {
		return agent.ErrTargetNotEmpty
	}
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 3) { // Rclone: directory not found
		return errors.New("无法确认网盘目录为空，未初始化仓库")
	}
	return ctx.Err()
}

// Discard filenames and keep memory bounded even on a large non-empty drive.
type listingCheck bool

func (c *listingCheck) Write(p []byte) (int, error) {
	if len(p) != 0 {
		*c = true
	}
	return len(p), nil
}
