//go:build !windows

package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
)

func cloudCopyFixture(t *testing.T) (*ResticEngine, CopySpec) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("PATH", root) // Never run a real rclone, even if validation regresses.
	r := &ResticEngine{Binary: filepath.Join(root, "restic"), RcloneRoots: []string{"cloud:root"}}
	spec := CopySpec{
		SrcRepoPath: t.TempDir(), SrcPassword: "source-key",
		DstRepoPath: "rclone:cloud:root/repo", DstPassword: "target-key",
		CacheDir: filepath.Join(root, "cache"), SourceSnapshotID: strings.Repeat("ac", 32),
	}
	t.Setenv("WANT_SRC", spec.SrcRepoPath)
	t.Setenv("WANT_ID", spec.SourceSnapshotID)
	const script = `#!/bin/sh
set -eu
: >> calls
[ "$RESTIC_REPOSITORY" = rclone:cloud:root/repo ]
[ "$RESTIC_PASSWORD" = target-key ]
case "$*" in *source-key*|*target-key*) exit 99;; esac
case "$3" in
  snapshots)
    phase=pre
    if [ -f copied ]; then phase=post; fi
    ;;
  copy)
    [ "$RESTIC_FROM_REPOSITORY" = "$WANT_SRC" ]
    [ "$RESTIC_FROM_PASSWORD" = source-key ]
    [ "$#" = 7 ]
    [ "$4" = --from-repo ]
    [ "$5" = "$WANT_SRC" ]
    [ "$6" = -- ]
    [ "$7" = "$WANT_ID" ]
    phase=copy
    ;;
  *) exit 99;;
esac
echo "$phase" >> calls
if [ "$phase" = "$FAIL_PHASE" ]; then
  detail='https://store.invalid/blob?X-Amz-Signature=signed-value account=alice@example.org source-key target-key'
  echo "stdout-private $detail"
  if [ "$FAIL_MODE" != stdout ]; then echo "stderr-private $detail" >&2; fi
  if [ "$FAIL_MODE" = lock ]; then exit 11; fi
  exit 1
fi
if [ "$phase" = copy ]; then : > copied; else echo '[]'; fi
`
	if err := os.WriteFile(r.Binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("rclone", []byte("#!/bin/sh\necho rclone >> calls\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return r, spec
}

func TestCloudCopyRejectsBeforeSideEffects(t *testing.T) {
	for _, name := range []string{"cloud-source", "cloud-to-cloud", "outside-root", "init-cloud", "short-id", "relative-source"} {
		t.Run(name, func(t *testing.T) {
			r, spec := cloudCopyFixture(t)
			switch name {
			case "cloud-source":
				spec.SrcRepoPath, spec.DstRepoPath = spec.DstRepoPath, spec.SrcRepoPath
			case "cloud-to-cloud":
				spec.SrcRepoPath = "rclone:cloud:root/other"
			case "outside-root":
				spec.DstRepoPath = "rclone:cloud:root2/repo"
			case "short-id":
				spec.SourceSnapshotID = "abcdef12"
			case "relative-source":
				spec.SrcRepoPath = "repo"
			case "init-cloud":
				spec.InitTargetIfEmpty = true
			}
			_, err := r.CopySnapshot(t.Context(), spec)
			if err == nil || (name == "outside-root" && !errors.Is(err, agent.ErrPathNotAllowed)) {
				t.Errorf("expected policy rejection, got %v", err)
			}
			if _, err := os.Stat("calls"); !os.IsNotExist(err) {
				t.Error("started restic or rclone before rejecting copy")
			}
			if paths, err := filepath.Glob("rclone:*"); err != nil || len(paths) != 0 {
				t.Errorf("unexpected local remote paths: %v, %v", paths, err)
			}
		})
	}
}

func TestCloudCopyFailurePrivacy(t *testing.T) {
	for _, tc := range []struct{ phase, mode, class, calls string }{
		{"pre", "both", "pre_copy_list_failed", "pre"},
		{"copy", "both", "tool_error", "pre copy"},
		{"copy", "stdout", "tool_error", "pre copy"},
		{"copy", "lock", "repo_locked", "pre copy"},
		{"post", "both", "post_copy_list_failed", "pre copy post"},
		{"post", "lock", "repo_locked", "pre copy post"},
	} {
		t.Run(tc.phase+"/"+tc.mode, func(t *testing.T) {
			r, spec := cloudCopyFixture(t)
			t.Setenv("FAIL_PHASE", tc.phase)
			t.Setenv("FAIL_MODE", tc.mode)
			res, err := r.CopySnapshot(t.Context(), spec)
			calls, readErr := os.ReadFile("calls")
			if readErr != nil || strings.Join(strings.Fields(string(calls)), " ") != tc.calls {
				t.Fatalf("validated restic calls = %q (%v), want %q", calls, readErr, tc.calls)
			}
			if err == nil || res == nil || res.Outcome != "failed" || res.RetryClass != tc.class || res.SourceSnapshotID != spec.SourceSnapshotID {
				t.Fatalf("want failure %s for requested snapshot, got %+v, %v", tc.class, res, err)
			}
			out := fmt.Sprintf("%v %+v", err, res)
			for _, secret := range []string{"stdout-private", "stderr-private", "store.invalid", "signed-value", "alice@example.org", spec.SrcPassword, spec.DstPassword} {
				if strings.Contains(out, secret) {
					t.Errorf("copy error or result leaked %q", secret)
				}
			}
		})
	}
}
