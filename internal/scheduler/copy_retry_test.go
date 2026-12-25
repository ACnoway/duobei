package scheduler

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type copyRetryFixture struct{ *copyWindowFixture }

func newCopyRetryFixture(t *testing.T, defaults string) *copyRetryFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell Restic stand-in")
	}
	f := &copyRetryFixture{newCopyWindowFixture(t)}
	root := filepath.Dir(f.r.db.Path)
	f.r.agentCfg.WorkDir = filepath.Join(root, "work")
	f.r.restic.Binary = filepath.Join(root, "restic")
	f.must(os.WriteFile(f.r.restic.Binary, []byte(`#!/bin/sh
case " $* " in
  *" cat "*) printf '{"id":"%s"}\n' "${RESTIC_REPOSITORY##*/}" ;;
  *" snapshots "*)
    if [ -f "$0.snapshots" ] && [ -f "$0.lock" ]; then exit 11; fi
    if [ -f "$0.snapshots" ]; then cat "$0.snapshots"; else echo '[]'; fi ;;
  *" copy "*)
    printf x >> "$0.calls"
    if [ ! -f "$0.ok" ]; then
      echo 'repository is already locked' >&2
      exit 11
    fi
    for sid in "$@"; do :; done
    printf '[{"id":"bbbbbbbb","original":"%s"}]\n' "$sid" > "$0.snapshots" ;;
  *) exit 1 ;;
esac
`), 0700))
	f.exec(`UPDATE flow_versions SET defaults_json=? WHERE flow_id=? AND rev=1`, defaults, f.id)
	f.capture(1, f.start) // Only the on_success branch is pending.
	return f
}

func (f *copyRetryFixture) scan(n int) {
	f.t.Helper()
	ctx := f.t.Context()
	start, done := make(chan struct{}), make(chan error, n)
	for range n {
		go func() { <-start; done <- f.r.DispatchDueCopies(ctx) }()
	}
	close(start)
	for range n {
		if err := <-done; err != nil {
			f.t.Error(err)
		}
	}
	f.r.scheduled.Wait() // Every scanner has finished adding work.
}

func (f *copyRetryFixture) wantCopy(state string, retries, calls int) sql.NullInt64 {
	f.t.Helper()
	var got string
	var count, attempts int
	var at sql.NullInt64
	f.must(f.r.db.SQL.QueryRowContext(f.t.Context(), `SELECT state,retry_count,retry_at,(SELECT count(*) FROM attempts)
		FROM deliveries WHERE flow_id=? AND step_id='immediate'`, f.id).Scan(&got, &count, &at, &attempts))
	log, err := os.ReadFile(f.r.restic.Binary + ".calls")
	f.must(err)
	if got != state || count != retries || attempts != calls || len(log) != calls {
		f.t.Fatalf("state=%s retries=%d attempts=%d copies=%d, want %s retries=%d attempts=copies=%d", got, count, attempts, len(log), state, retries, calls)
	}
	return at
}

func (f *copyRetryFixture) wantStopped(state string, retries, calls int) {
	f.t.Helper()
	if at := f.wantCopy(state, retries, calls); at.Valid {
		f.t.Fatalf("unexpected retry_at=%d", at.Int64)
	}
	f.scan(1)
	if at := f.wantCopy(state, retries, calls); at.Valid {
		f.t.Fatalf("scan rearmed retry_at=%d", at.Int64)
	}
}

func TestCopyRetryBackoff(t *testing.T) {
	f := newCopyRetryFixture(t, `{"copyRetries":2}`)
	backoff := func(scans, retries int, minDelay, maxDelay time.Duration) sql.NullInt64 {
		t.Helper()
		minAt := time.Now().Add(minDelay).UnixMilli()
		f.scan(scans)
		maxAt := time.Now().Add(maxDelay).UnixMilli()
		at := f.wantCopy("failed", retries, retries+1)
		if !at.Valid || at.Int64 < minAt || at.Int64 > maxAt {
			t.Fatalf("retry_at=%v, want [%d,%d]", at, minAt, maxAt)
		}
		return at
	}
	unchanged := func(want sql.NullInt64) {
		t.Helper()
		f.scan(1)
		if got := f.wantCopy("failed", 0, 1); got != want {
			t.Fatalf("blocked scan changed retry_at from %v to %v", want, got)
		}
	}
	unchanged(backoff(1, 0, 30*time.Second, 38*time.Second))
	const due = `UPDATE deliveries SET retry_at=1 WHERE step_id='immediate'`
	f.exec(due)
	f.exec(`UPDATE system_state SET paused=1 WHERE id=1`)
	unchanged(sql.NullInt64{Int64: 1, Valid: true})
	f.exec(`UPDATE system_state SET paused=0 WHERE id=1;
		INSERT INTO maintenance_holds VALUES('immediate','other',1)`)
	unchanged(sql.NullInt64{Int64: 1, Valid: true})
	f.exec(`DELETE FROM maintenance_holds WHERE holder_id='other'`)

	f.r = NewRunner(f.r.db, f.r.vault, f.r.restic, f.r.agentCfg)
	backoff(4, 1, 60*time.Second, 75*time.Second)
	f.exec(due)
	f.scan(1)
	f.wantStopped("failed", 2, 3)
}

func TestCopyRetryClearsDeadline(t *testing.T) {
	for _, name := range []string{"success", "manual"} {
		t.Run(name, func(t *testing.T) {
			f := newCopyRetryFixture(t, `{"copyRetries":2}`)
			f.scan(1)
			if at := f.wantCopy("failed", 0, 1); !at.Valid {
				t.Fatal("missing deadline after first failure")
			}
			if name == "success" {
				f.must(os.WriteFile(f.r.restic.Binary+".ok", nil, 0600))
				f.exec(`UPDATE deliveries SET retry_at=1 WHERE step_id='immediate'`)
				f.scan(1)
				f.wantStopped("verified", 1, 2)
				return
			}
			// Manual takeover before the deadline must disarm even on failure.
			spec := ReplicationSpec{FlowID: f.id, FlowRev: 1, StepID: "immediate",
				SourceRepoID: "src", TargetRepoID: "immediate", RetryFailedOnly: true}
			f.must(f.r.db.SQL.QueryRowContext(t.Context(), `SELECT batch_id FROM deliveries WHERE step_id='immediate'`).Scan(&spec.BatchID))
			if _, err := f.r.ReplicateBatch(t.Context(), "u", spec); err == nil {
				t.Fatal("manual copy unexpectedly succeeded")
			}
			f.wantStopped("failed", 0, 2)
		})
	}
}

// The tool completed the copy but could not confirm it. Reconcile on the
// next attempt by inspecting the target, without repeating the copy command.
func TestCopyRetryAfterLostConfirmation(t *testing.T) {
	f := newCopyRetryFixture(t, `{"copyRetries":1}`)
	tool := f.r.restic.Binary
	f.must(os.WriteFile(tool+".ok", nil, 0600))
	f.must(os.WriteFile(tool+".lock", nil, 0600))
	f.scan(1)
	if !f.wantCopy("failed", 0, 1).Valid {
		t.Fatal("missing retry after post-copy list lock")
	}
	f.must(os.Remove(tool + ".lock"))
	f.exec(`UPDATE deliveries SET retry_at=1 WHERE step_id='immediate'`)
	f.scan(2)
	var ok bool
	f.must(f.r.db.SQL.QueryRow(`SELECT state='verified' AND retry_count=1 AND retry_at IS NULL AND (SELECT count(*) FROM attempts)=2 AND (SELECT count(*) FROM checks)=1 FROM deliveries WHERE step_id='immediate'`).Scan(&ok))
	log, err := os.ReadFile(tool + ".calls")
	f.must(err)
	if !ok || string(log) != "x" {
		t.Fatalf("failed to reconcile: ok=%v copies=%d", ok, len(log))
	}
}

func TestCopyRetryRequiresOptIn(t *testing.T) {
	for _, defaults := range []string{`{"retries":2}`, `{}`} {
		t.Run(defaults, func(t *testing.T) {
			f := newCopyRetryFixture(t, defaults)
			f.scan(1)
			f.wantStopped("failed", 0, 1)
		})
	}
}
