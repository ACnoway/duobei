//go:build !windows

package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCloudCopyGrantChanges(t *testing.T) {
	for _, phase := range []string{"list", "copy", "identity", "pre-write-swap", "post-write-swap", "lock"} {
		t.Run(phase, func(t *testing.T) {
			f := newCopyWindowFixture(t)
			root := filepath.Dir(f.r.db.Path)
			f.r.agentCfg.WorkDir = filepath.Join(root, "work")
			tool := filepath.Join(root, "restic")
			f.r.restic.Binary = tool
			f.r.restic.RcloneRoots = []string{"drive:root"}
			f.exec(`UPDATE repositories SET locator='rclone:drive:root/immediate',physical_key='rclone:drive:root/immediate' WHERE id='immediate'`)
			f.exec(`UPDATE flow_versions SET defaults_json='{"copyRetries":2}'`)
			f.capture(1, f.start)
			// Pause one command so a real SQLite grant update happens while the
			// external tool is running. A stale claim must never verify the batch.
			t.Setenv("PAUSE_AT", phase)
			f.must(os.WriteFile(tool, []byte(`#!/bin/sh
set -eu
pause() {
  if [ "$PAUSE_AT" = "$1" ] && [ ! -f "$0.resume" ]; then
    : > "$0.waiting"
    while [ ! -f "$0.resume" ]; do sleep .02; done
  fi
}
case " $* " in
  *" cat "*)
    id=${RESTIC_REPOSITORY##*/}
    if [ "$id" = immediate ] && [ ! -f "$0.resume" ]; then
      case "$PAUSE_AT" in
        identity) id=replaced ;;
        pre-write-swap) if [ -f "$0.listed" ]; then id=replaced; fi ;;
        post-write-swap) if [ -f "$0.snapshots" ]; then id=replaced; fi ;;
      esac
    fi
    printf '{"id":"%s"}\n' "$id" ;;
  *" snapshots "*)
    : > "$0.listed"
    pause list
    pause lock
    if [ "$PAUSE_AT" = lock ] && [ ! -f "$0.locked" ]; then : > "$0.locked"; exit 11; fi
    if [ -f "$0.snapshots" ]; then cat "$0.snapshots"; else echo '[]'; fi ;;
  *" copy "*)
    printf x >> "$0.calls"
    pause copy
    for sid in "$@"; do :; done
    printf '[{"id":"%s","original":"%s"}]\n' "$sid" "$sid" > "$0.snapshots" ;;
  *) exit 1 ;;
esac
`), 0700))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer func() { cancel(); f.r.scheduled.Wait() }()
			f.must(f.r.DispatchDueCopies(ctx))
			if phase == "list" || phase == "copy" || phase == "lock" {
				for {
					if _, err := os.Stat(tool + ".waiting"); err == nil {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal("tool never reached grant check")
					case <-time.After(10 * time.Millisecond):
					}
				}
				// Even restoring the same permissions changes the grant revision.
				f.exec(`UPDATE repositories SET grant_rev=grant_rev+1 WHERE id='immediate'`)
				f.must(os.WriteFile(tool+".resume", nil, 0600))
			}
			f.r.scheduled.Wait()
			var batch string
			f.must(f.r.db.SQL.QueryRow(`SELECT batch_id FROM deliveries WHERE step_id='immediate' AND state='failed'
				AND retry_at IS NULL AND NOT EXISTS(SELECT 1 FROM checks) AND NOT EXISTS(SELECT 1 FROM repo_holds)
				AND NOT EXISTS(SELECT 1 FROM replicas WHERE repo_id='immediate')`).Scan(&batch))
			if phase != "copy" && phase != "post-write-swap" {
				if _, err := os.Stat(tool + ".calls"); !os.IsNotExist(err) {
					t.Fatal("uploaded after grant or repository identity changed")
				}
			}
			f.must(os.WriteFile(tool+".resume", nil, 0600))
			out, err := f.r.ReplicateBatch(ctx, "u", ReplicationSpec{Mode: "online", FlowID: f.id, FlowRev: 1, StepID: "immediate", BatchID: batch,
				SourceRepoID: "src", TargetRepoID: "immediate", RetryFailedOnly: true})
			f.must(err)
			calls, err := os.ReadFile(tool + ".calls")
			f.must(err)
			if string(calls) != "x" || out.State != "verified" || out.BatchID != batch {
				t.Fatalf("manual reconciliation: %d copies, %+v", len(calls), out)
			}
		})
	}
}
