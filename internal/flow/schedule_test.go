package flow_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/flow"
)

func TestCronAcrossFractionalOffsetsAndRepeatedHour(t *testing.T) {
	for _, tc := range []struct{ zone, after, want string }{
		{"Asia/Kolkata", "2026-12-19T00:45:00+05:30", "2026-12-19T01:00:00+05:30"},
		{"Asia/Kathmandu", "2026-12-19T00:50:00+05:45", "2026-12-19T01:00:00+05:45"},
		{"America/New_York", "2026-11-01T01:00:00-04:00", "2026-11-02T01:00:00-05:00"},
	} {
		after, err := time.Parse(time.RFC3339, tc.after)
		if err != nil {
			t.Fatal(err)
		}
		got, err := flow.NextTriggers(flow.ScheduleSpec{Trigger: "cron", Expr: "0 1 * * *"}, tc.zone, after, 1)
		if err != nil || len(got) != 1 || got[0].FireAt != tc.want {
			t.Fatalf("%s: got %v, %v, want %s", tc.zone, got, err, tc.want)
		}
	}
}

func TestInvalidClockRules(t *testing.T) {
	for _, rule := range []flow.ScheduleSpec{
		{Trigger: "interval"}, {Trigger: "cron", Expr: "0, 1 * * *"},
		{Trigger: "cron", Expr: "1/9223372036854775807 1 * * *"},
	} {
		if _, err := flow.NextTriggers(rule, "UTC", time.Now(), 1); err == nil {
			t.Fatalf("accepted %+v", rule)
		}
	}
}

func TestSevenDay28Vs1AndCrossMonthCatchup(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")

	// Generate 7 days * 4 snapshots/day = 28 complete batches (Dec 14..Dec 20, 2026)
	startDay := time.Date(2026, 12, 14, 0, 0, 0, 0, loc)
	var batches []flow.BatchCandidate
	for d := 0; d < 7; d++ {
		for h := 0; h < 24; h += 6 {
			ts := startDay.AddDate(0, 0, d).Add(time.Duration(h) * time.Hour)
			batches = append(batches, flow.BatchCandidate{
				ID:         fmt.Sprintf("b_%d_%02d", d+1, h),
				CapturedAt: ts.UTC().UnixMilli(),
				Complete:   true,
			})
		}
	}

	// Daily branch: 01:00 every day, previous_day, select=all -> 7 triggers = 28 selected
	dailyRule := flow.ScheduleSpec{
		Trigger: "cron", Expr: "0 1 * * *", SelectionWindow: "previous_day", Select: "all",
	}
	dailyCursor := startDay
	dailyCutoff := startDay.AddDate(0, 0, 7).Add(2 * time.Hour) // Dec 21 02:00
	dailyWindows, err := flow.ExpandDueWindows(dailyRule, "Asia/Shanghai", dailyCursor, dailyCutoff, 32)
	if err != nil {
		t.Fatalf("ExpandDueWindows daily: %v", err)
	}
	dailySelected := 0
	for _, w := range dailyWindows {
		dec := flow.SelectBatches(w, "all", "Asia/Shanghai", batches)
		dailySelected += len(dec.Selected)
	}
	if dailySelected != 28 {
		t.Fatalf("expected daily branch to select 28 batches, got %d", dailySelected)
	}

	// Weekly branch: Monday 03:00 (Dec 21 is Monday), previous_seven_days, latest_in_window -> 1 selected, 27 skipped
	weeklyRule := flow.ScheduleSpec{
		Trigger: "cron", Expr: "0 3 * * 1", SelectionWindow: "previous_seven_days", Select: "latest_in_window",
	}
	weeklyWindows, err := flow.ExpandDueWindows(weeklyRule, "Asia/Shanghai", startDay.Add(4*time.Hour), startDay.AddDate(0, 0, 7).Add(4*time.Hour), 10)
	if err != nil || len(weeklyWindows) != 1 {
		t.Fatalf("expected 1 weekly window, got %d (err=%v)", len(weeklyWindows), err)
	}
	wDec := flow.SelectBatches(weeklyWindows[0], "latest_in_window", "Asia/Shanghai", batches)
	if len(wDec.Selected) != 1 || len(wDec.Skipped) != 27 {
		t.Fatalf("expected 1 selected and 27 skipped, got selected=%d skipped=%d", len(wDec.Selected), len(wDec.Skipped))
	}

	// Cross-month every-3-days calendar catchup (missed 2 rounds across Jan -> Feb, last_per_day -> 6 batches!)
	janStart := time.Date(2026, 1, 29, 0, 0, 0, 0, loc)
	var crossBatches []flow.BatchCandidate
	for d := 0; d < 6; d++ {
		for _, h := range []int{6, 18} {
			ts := janStart.AddDate(0, 0, d).Add(time.Duration(h) * time.Hour)
			crossBatches = append(crossBatches, flow.BatchCandidate{
				ID:         fmt.Sprintf("cm_d%d_h%02d", d+1, h),
				CapturedAt: ts.UTC().UnixMilli(),
				Complete:   true,
			})
		}
	}
	calRule := flow.ScheduleSpec{
		Trigger:         "calendar",
		Seconds:         3 * 86400, // every 3 days continuously across month boundaries
		Anchor:          "2026-02-01T02:00:00+08:00",
		SelectionWindow: "previous_three_days",
		Select:          "last_per_day",
	}
	calCursor := time.Date(2026, 1, 30, 0, 0, 0, 0, loc)
	calCutoff := time.Date(2026, 2, 4, 3, 0, 0, 0, loc) // misses Feb 1 02:00 and Feb 4 02:00
	calWins, err := flow.ExpandDueWindows(calRule, "Asia/Shanghai", calCursor, calCutoff, 10)
	if err != nil || len(calWins) != 2 {
		t.Fatalf("expected 2 missed cross-month windows, got %d (err=%v)", len(calWins), err)
	}
	merged := flow.EvaluateCatchup(calWins, "last_per_day", "merge", "Asia/Shanghai", crossBatches)
	if len(merged) != 1 || len(merged[0].Selected) != 6 {
		t.Fatalf("expected merged catchup with 6 daily-final batches, got groups=%d selected=%d", len(merged), len(merged[0].Selected))
	}

	// Next 5 triggers preview in DST timezone
	dstList, err := flow.NextTriggers(dailyRule, "America/New_York", time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC), 5)
	if err != nil || len(dstList) != 5 {
		t.Fatalf("expected 5 DST previews, got %d err=%v", len(dstList), err)
	}
}

func TestCopyWindowPreviewBoundaries(t *testing.T) {
	for _, tc := range []struct {
		date  string
		hours int
	}{{"2026-03-08T00:00:00-05:00", 23}, {"2026-11-01T00:00:00-04:00", 25}} {
		start, err := time.Parse(time.RFC3339, tc.date)
		if err != nil {
			t.Fatal(err)
		}
		rule := flow.ScheduleSpec{Trigger: "cron", Expr: "0 2 * * *", SelectionWindow: "closed_days"}
		points, err := flow.NextTriggers(rule, "America/New_York", start.Add(12*time.Hour), 2)
		if err != nil || len(points) != 2 || points[0].StartMs != start.UnixMilli() || points[0].EndMs != start.Add(time.Duration(tc.hours)*time.Hour).UnixMilli() || points[1].StartMs != points[0].EndMs {
			t.Fatalf("%s: incorrect closed days: %+v: %v", tc.date, points, err)
		}
	}
	after := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, rule := range []flow.ScheduleSpec{
		{Trigger: "interval", Seconds: 60, Anchor: "2026-12-01T00:00:01.123456Z", SelectionWindow: "since_previous"},
		{Trigger: "cron", Expr: "0 0 29 2 *", SelectionWindow: "since_previous"},
	} {
		list, err := flow.NextTriggers(rule, "UTC", after, 2)
		if err != nil || len(list) != 2 || list[0].StartMs != after.UnixMilli() || list[0].EndMs != list[1].StartMs {
			t.Fatalf("preview: %+v %v", list, err)
		}
		restart, err := flow.NextTriggers(rule, "UTC", time.UnixMilli(list[0].FireAtMs), 1)
		if err != nil || len(restart) != 1 || restart[0] != list[1] {
			t.Fatalf("resume: %+v vs %+v: %v", restart, list[1], err)
		}
	}
}
