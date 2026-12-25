package scheduler

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

const copyWeek = 7 * 24 * time.Hour

type copyWindowFixture struct {
	t     *testing.T
	r     *Runner
	plan  *flow.CompiledFlow
	id    string
	start time.Time
}

func (f *copyWindowFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *copyWindowFixture) exec(query string, args ...any) {
	f.t.Helper()
	_, err := f.r.db.SQL.ExecContext(f.t.Context(), query, args...)
	f.must(err)
}

func newCopyWindowFixture(t *testing.T) *copyWindowFixture {
	t.Helper()
	ctx := t.Context()
	f := &copyWindowFixture{t: t}
	loc, err := time.LoadLocation("Asia/Shanghai")
	f.must(err)
	f.start = time.Date(2025, 1, 27, 2, 0, 0, 0, loc) // Monday; the first week crosses into February.
	root, err := filepath.EvalSymlinks(t.TempDir())
	f.must(err)
	db, err := store.Open(ctx, filepath.Join(root, "panel.db"))
	f.must(err)
	t.Cleanup(func() { db.Close() })
	v := vault.New(db, filepath.Join(root, "master.key"))
	f.must(v.InitAuto(ctx))
	source := filepath.Join(root, "data")
	f.must(os.Mkdir(source, 0700))
	f.r = NewRunner(db, v, &engine.ResticEngine{}, agent.Config{AllowedSources: []string{source}, AllowedRepos: []string{root}})
	f.exec(`INSERT INTO users(id,login,password_hash) VALUES('u','user','hash');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json,is_local,max_concurrency) VALUES('n','u','node',X'01','{}',1,1);
		INSERT INTO endpoints(id,owner_id,kind,node_id,config_json) VALUES('e','u','node_local','n','{}')`)
	secret, err := v.CreateCredential(ctx, "u", "test", "restic_password", []byte("fixture"))
	f.must(err)
	for _, id := range []string{"src", "all", "latest", "daily", "immediate"} {
		path := filepath.Join(root, id)
		f.must(os.Mkdir(path, 0700))
		f.exec(`INSERT INTO repositories(id,endpoint_id,locator,physical_key,native_id,origin,secret_ref,can_write)
			VALUES(?,'e',?,?,?,'managed',?,1)`, id, path, id, id, secret.ID)
	}
	cfg, err := json.Marshal(flow.CaptureConfig{Paths: []string{source}})
	f.must(err)
	branch := func(id, obligation string, rule flow.ScheduleSpec) flow.StepSpec {
		return flow.StepSpec{ID: id, Op: "replicate", RunnerID: "n", SourceID: "src", TargetID: id, Requires: []string{"capture"},
			Config: json.RawMessage(`{"mode":"online","obligation":"` + obligation + `"}`), Schedule: rule}
	}
	f.plan, err = flow.Compile(flow.FlowSpec{Name: "windows", Defaults: flow.Defaults{Timezone: loc.String(), Missed: "merge"}, Steps: []flow.StepSpec{
		{ID: "capture", Op: "capture", RunnerID: "n", TargetID: "src", Config: cfg, Schedule: flow.ScheduleSpec{Trigger: "interval", Seconds: 6 * 3600}},
		branch("all", "every", flow.ScheduleSpec{Trigger: "interval", Seconds: 7 * 86400, Select: "all", SelectionWindow: "since_previous"}),
		branch("latest", "selected", flow.ScheduleSpec{Trigger: "calendar", Seconds: 7 * 86400, Select: "latest_in_window", SelectionWindow: "since_previous"}),
		branch("daily", "selected", flow.ScheduleSpec{Trigger: "cron", Expr: "0 2 * * 1", Select: "last_per_day", SelectionWindow: "closed_days"}),
		branch("immediate", "every", flow.ScheduleSpec{Trigger: "on_success", Select: "all"}),
	}})
	f.must(err)
	published, rev, err := flow.PublishFlow(ctx, db, "", "u", 0, f.plan)
	f.must(err)
	f.id = published.ID
	f.must(f.r.SetCaptureEnabled(ctx, "u", f.id, rev, true, f.start))
	return f
}

func (f *copyWindowFixture) capture(rev int, at time.Time) {
	f.t.Helper()
	ctx, ms := f.t.Context(), at.UnixMilli()
	batch := fmt.Sprintf("b%d", ms)
	run, step, replica := "run-"+batch, "step-"+batch, "src-"+batch
	f.must(f.r.db.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO flow_runs(id,flow_id,rev,trigger_key,state,started_at,finished_at)
			VALUES(?,?,?,?,'success',?,?)`, run, f.id, rev, fmt.Sprintf("schedule:%d:%d", rev, ms), ms, ms); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO step_runs(id,run_id,flow_id,rev,step_id,state) VALUES(?,?,?,?,'capture','succeeded')`, step, run, f.id, rev); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO batches(id,flow_id,capture_run,captured_at,complete,provenance) VALUES(?,?,?,?,1,'captured')`, batch, f.id, step, ms); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO replicas(id,batch_id,repo_id,format,locator,state) VALUES(?,?,'src','restic',?,'verified_upload')`, replica, batch, fmt.Sprintf("%064x", ms)); err != nil {
			return err
		}
		return queueCopies(ctx, tx, run, batch, replica)
	}))
}

// One letter per capture, oldest first. A wrong obligation or input pin must never match.
func (f *copyWindowFixture) want(step, expected string) {
	f.t.Helper()
	var got string
	f.must(f.r.db.SQL.QueryRowContext(f.t.Context(), `SELECT coalesce(group_concat(mark,''),'') FROM (
		SELECT CASE WHEN d.source_replica_id IS NOT 'src-'||b.id OR d.rev<>s.rev OR d.target_id<>d.step_id THEN '!'
			WHEN d.state='waiting_window' AND d.required=1 THEN 'W'
			WHEN d.state='pending' AND d.required=1 THEN 'P'
			WHEN d.state='skipped' AND d.required=0 THEN 'S' ELSE '?' END AS mark
		FROM deliveries d JOIN batches b ON b.id=d.batch_id JOIN step_runs s ON s.id=b.capture_run
		WHERE d.flow_id=? AND d.step_id=? ORDER BY b.captured_at,b.id)`, f.id, step).Scan(&got))
	if got != expected {
		f.t.Fatalf("%s: got %q, want %q", step, got, expected)
	}
}

func (f *copyWindowFixture) next(step string, expected time.Time) {
	f.t.Helper()
	var ms int64
	f.must(f.r.db.SQL.QueryRowContext(f.t.Context(), `SELECT next_at FROM step_schedules WHERE flow_id=? AND rev=1 AND step_id=?`, f.id, step).Scan(&ms))
	if ms != expected.UnixMilli() {
		f.t.Fatalf("%s next_at: got %v, want %v", step, time.UnixMilli(ms).In(expected.Location()), expected)
	}
}

func TestCopyWindowsWeeklySelection(t *testing.T) {
	f := newCopyWindowFixture(t)
	first := f.start.Add(copyWeek)
	for i := 0; i <= 28; i++ { // Include both edges of [enable, first).
		f.capture(1, f.start.Add(time.Duration(i)*6*time.Hour))
	}
	f.must(f.r.EvaluateDueCopyWindows(t.Context(), first.Add(-time.Millisecond)))
	for _, step := range []string{"all", "latest", "daily"} {
		f.next(step, first)
		f.want(step, strings.Repeat("W", 29))
	}
	f.want("immediate", strings.Repeat("P", 29))
	f.must(f.r.EvaluateDueCopyWindows(t.Context(), first))
	f.want("all", strings.Repeat("P", 28)+"W")
	f.want("latest", strings.Repeat("S", 27)+"PW")
	f.want("daily", strings.Repeat("SSSP", 7)+"W")
	f.want("immediate", strings.Repeat("P", 29))
}

func TestCopyWindowsPausedCatchup(t *testing.T) {
	f := newCopyWindowFixture(t)
	ctx := t.Context()
	first, third := f.start.Add(copyWeek), f.start.Add(3*copyWeek)
	f.capture(1, f.start)
	for i := 1; i <= 3; i++ {
		at := f.start.Add(time.Duration(i) * copyWeek)
		f.capture(1, at.Add(-time.Millisecond)) // Same Shanghai day as the 02:00 tick.
		f.capture(1, at)
	}
	late := third.Add(24 * time.Hour)
	unchanged := func() {
		t.Helper()
		f.must(f.r.EvaluateDueCopyWindows(ctx, late))
		for _, step := range []string{"all", "latest", "daily"} {
			f.next(step, first)
			f.want(step, "WWWWWWW")
		}
	}
	f.must(f.r.SetCaptureEnabled(ctx, "u", f.id, 1, false, third))
	unchanged()
	f.must(f.r.SetCaptureEnabled(ctx, "u", f.id, 1, true, late))
	f.exec(`UPDATE system_state SET paused=1 WHERE id=1`)
	unchanged()
	f.exec(`UPDATE system_state SET paused=0 WHERE id=1`)
	f.r.vault.Lock()
	unchanged()
	f.must(f.r.vault.LoadAndTryUnlock(ctx))

	f.exec(`CREATE TABLE decisions(step TEXT,batch TEXT);
		CREATE TRIGGER record_decision AFTER UPDATE OF state ON deliveries BEGIN INSERT INTO decisions VALUES(NEW.step_id,NEW.batch_id); END`)
	start, done := make(chan struct{}), make(chan error, 4)
	for range cap(done) {
		go func() { <-start; done <- f.r.EvaluateDueCopyWindows(ctx, late) }()
	}
	close(start)
	for range cap(done) {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	f.must(f.r.EvaluateDueCopyWindows(ctx, late))
	f.want("all", "PPPPPPW")
	f.want("latest", "SPSPSPW")
	f.want("daily", "PSPSPWW") // Use the tick's midnight, not the scan's.
	var duplicates int
	f.must(f.r.db.SQL.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM decisions GROUP BY step,batch HAVING count(*)>1)`).Scan(&duplicates))
	if duplicates != 0 {
		t.Fatalf("%d deliveries selected more than once", duplicates)
	}
	fourth := third.Add(copyWeek)
	for _, step := range []string{"all", "latest", "daily"} {
		f.next(step, fourth)
	}
	f.must(f.r.EvaluateDueCopyWindows(ctx, fourth))
	f.want("daily", "PSPSPSP")
}

func TestCopyWindowsRollbackAndRevision(t *testing.T) {
	f := newCopyWindowFixture(t)
	ctx := t.Context()
	first := f.start.Add(copyWeek)
	f.capture(1, f.start)
	f.capture(1, first.Add(-time.Millisecond))
	for _, fault := range []string{
		`AFTER UPDATE OF state ON deliveries WHEN NEW.step_id='latest' AND NEW.state='pending'`,
		`BEFORE UPDATE OF next_at ON step_schedules WHEN OLD.step_id='latest' AND NEW.next_at IS NOT OLD.next_at`,
	} {
		f.exec(`CREATE TRIGGER fail_window ` + fault + ` BEGIN SELECT RAISE(ABORT,'injected'); END`)
		_ = f.r.EvaluateDueCopyWindows(ctx, first) // The persisted state, not error propagation, is the contract.
		f.next("latest", first)
		f.want("latest", "WW")
		f.exec(`DROP TRIGGER fail_window`)
	}
	f.must(f.r.EvaluateDueCopyWindows(ctx, first))
	f.want("latest", "SP")
	f.next("latest", first.Add(copyWeek))

	f.capture(1, first)
	_, rev, err := flow.PublishFlow(ctx, f.r.db, f.id, "u", 1, f.plan)
	f.must(err)
	f.must(f.r.SetCaptureEnabled(ctx, "u", f.id, rev, true, first))
	f.capture(rev, first.Add(time.Hour))
	f.must(f.r.EvaluateDueCopyWindows(ctx, first.Add(copyWeek)))
	f.want("latest", "SPWP") // The previous revision's waiting input is not a candidate.
}

func TestCopyWindowsLateAndBounded(t *testing.T) {
	f := newCopyWindowFixture(t)
	ctx := t.Context()
	first := f.start.Add(copyWeek)
	f.capture(1, f.start.Add(2*time.Hour))
	f.must(f.r.EvaluateDueCopyWindows(ctx, first))
	// Insert both older and newer candidates after the original decision.
	f.capture(1, f.start.Add(time.Hour))
	f.capture(1, f.start.Add(3*time.Hour))
	f.capture(1, first.Add(time.Hour))
	f.must(f.r.EvaluateDueCopyWindows(ctx, f.start.Add(70*copyWeek)))
	f.next("all", f.start.Add(66*copyWeek))
	f.want("all", "PPPP")
	f.want("latest", "SPPP")
	f.want("daily", "SPPP")
	f.must(f.r.EvaluateDueCopyWindows(ctx, f.start.Add(70*copyWeek)))
	f.next("all", f.start.Add(71*copyWeek))
	f.want("latest", "SPPP")
}
