package flow

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

type TriggerPreview struct {
	FireAt      string `json:"fireAt"`
	FireAtMs    int64  `json:"fireAtMs"`
	WindowKey   string `json:"windowKey"`
	WindowStart string `json:"windowStart"`
	WindowEnd   string `json:"windowEnd"`
	StartMs     int64  `json:"startMs"`
	EndMs       int64  `json:"endMs"`
}

type BatchCandidate struct {
	ID         string
	CapturedAt int64 // UTC millis
	Complete   bool
}

type SelectionDecision struct {
	Window   TriggerPreview
	Selected []BatchCandidate
	Skipped  []BatchCandidate
}

// ParseTimezone loads an IANA timezone, defaulting to UTC.
func ParseTimezone(tz string) (*time.Location, error) {
	if strings.TrimSpace(tz) == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(tz)
}

// NextTriggers computes up to count future trigger times strictly after `after` along with their selection windows.
func NextTriggers(rule ScheduleSpec, tzName string, after time.Time, count int) ([]TriggerPreview, error) {
	if count <= 0 {
		return nil, nil
	}
	loc, err := ParseTimezone(tzName)
	if err != nil {
		return nil, err
	}
	var list []TriggerPreview
	switch rule.Trigger {
	case "", "manual", "on_success":
		return []TriggerPreview{}, nil
	case "interval":
		list, err = nextIntervalTriggers(rule, loc, after, count)
	case "calendar":
		list, err = nextCalendarTriggers(rule, loc, after, count)
	case "cron":
		list, err = nextCronTriggers(rule, loc, after, count)
	default:
		return nil, fmt.Errorf("unsupported trigger %q", rule.Trigger)
	}
	// Both preview and execution start at activation (or the last durable
	// tick), never at an inferred previous cron tick or a rolling 24h offset.
	if rule.SelectionWindow == "since_previous" || rule.SelectionWindow == "closed_days" {
		previous := after.In(loc)
		for i, point := range list {
			fire := time.UnixMilli(point.FireAtMs).In(loc)
			list[i] = buildPreview(rule, loc, fire, previous)
			previous = fire
		}
	}
	return list, err
}

// ExpandDueWindows returns all trigger points strictly after `cursor` and <= `cutoff`.
func ExpandDueWindows(rule ScheduleSpec, tzName string, cursor, cutoff time.Time, maxWindows int) ([]TriggerPreview, error) {
	if maxWindows <= 0 {
		maxWindows = 64
	}
	if !cutoff.After(cursor) {
		return nil, nil
	}
	candidates, err := NextTriggers(rule, tzName, cursor, maxWindows)
	if err != nil {
		return nil, err
	}
	var due []TriggerPreview
	for _, tp := range candidates {
		if tp.FireAtMs <= cutoff.UTC().UnixMilli() {
			due = append(due, tp)
		} else {
			break
		}
	}
	return due, nil
}

// SelectBatches applies selection rules (`all`, `last_per_day`, `latest_in_window`) to complete batches in [start, end).
func SelectBatches(window TriggerPreview, selectMode string, tzName string, batches []BatchCandidate) SelectionDecision {
	loc, err := ParseTimezone(tzName)
	if err != nil {
		loc = time.UTC
	}
	if selectMode == "" {
		selectMode = "all"
	}

	// Filter only complete batches within [StartMs, EndMs), sorted deterministically by (CapturedAt, ID).
	inWindow := make([]BatchCandidate, 0)
	for _, b := range batches {
		if !b.Complete {
			continue
		}
		if b.CapturedAt >= window.StartMs && b.CapturedAt < window.EndMs {
			inWindow = append(inWindow, b)
		}
	}
	sort.Slice(inWindow, func(i, j int) bool {
		if inWindow[i].CapturedAt != inWindow[j].CapturedAt {
			return inWindow[i].CapturedAt < inWindow[j].CapturedAt
		}
		return inWindow[i].ID < inWindow[j].ID
	})

	dec := SelectionDecision{Window: window}
	if len(inWindow) == 0 {
		return dec
	}

	switch selectMode {
	case "all":
		dec.Selected = inWindow
	case "latest_in_window":
		dec.Selected = []BatchCandidate{inWindow[len(inWindow)-1]}
		if len(inWindow) > 1 {
			dec.Skipped = append(dec.Skipped, inWindow[:len(inWindow)-1]...)
		}
	case "last_per_day":
		lastByDay := make(map[string]int)
		for i, b := range inWindow {
			dayKey := time.UnixMilli(b.CapturedAt).In(loc).Format("2006-01-02")
			lastByDay[dayKey] = i
		}
		for i, b := range inWindow {
			dayKey := time.UnixMilli(b.CapturedAt).In(loc).Format("2006-01-02")
			if lastByDay[dayKey] == i {
				dec.Selected = append(dec.Selected, b)
			} else {
				dec.Skipped = append(dec.Skipped, b)
			}
		}
	default:
		dec.Selected = inWindow
	}
	return dec
}

// EvaluateCatchup applies missed policy (`replay`, `merge`, `skip`) across one or more due windows.
// In `merge` mode, multiple missed windows are merged into one combined batch selection WITHOUT losing per-window rules.
func EvaluateCatchup(windows []TriggerPreview, selectMode, missedPolicy, tzName string, batches []BatchCandidate) []SelectionDecision {
	if len(windows) == 0 {
		return nil
	}
	if missedPolicy == "" {
		missedPolicy = "merge"
	}
	if missedPolicy == "skip" && len(windows) > 1 {
		// Skip all older missed windows and only evaluate the latest window
		var out []SelectionDecision
		for _, w := range windows[:len(windows)-1] {
			out = append(out, SelectionDecision{Window: w})
		}
		out = append(out, SelectBatches(windows[len(windows)-1], selectMode, tzName, batches))
		return out
	}
	if missedPolicy == "merge" && len(windows) > 1 {
		seenSelected := make(map[string]bool)
		seenSkipped := make(map[string]bool)
		merged := SelectionDecision{
			Window: TriggerPreview{
				FireAt:      windows[len(windows)-1].FireAt,
				FireAtMs:    windows[len(windows)-1].FireAtMs,
				WindowKey:   windows[0].WindowKey + ".." + windows[len(windows)-1].WindowKey,
				WindowStart: windows[0].WindowStart,
				WindowEnd:   windows[len(windows)-1].WindowEnd,
				StartMs:     windows[0].StartMs,
				EndMs:       windows[len(windows)-1].EndMs,
			},
		}
		for _, w := range windows {
			d := SelectBatches(w, selectMode, tzName, batches)
			for _, b := range d.Selected {
				if !seenSelected[b.ID] {
					seenSelected[b.ID] = true
					merged.Selected = append(merged.Selected, b)
				}
			}
			for _, b := range d.Skipped {
				if !seenSelected[b.ID] && !seenSkipped[b.ID] {
					seenSkipped[b.ID] = true
					merged.Skipped = append(merged.Skipped, b)
				}
			}
		}
		return []SelectionDecision{merged}
	}

	// Default / replay: evaluate each window independently.
	out := make([]SelectionDecision, 0, len(windows))
	for _, w := range windows {
		out = append(out, SelectBatches(w, selectMode, tzName, batches))
	}
	return out
}

func nextIntervalTriggers(rule ScheduleSpec, loc *time.Location, after time.Time, count int) ([]TriggerPreview, error) {
	if rule.Seconds <= 0 || int64(rule.Seconds) > int64((1<<63-1)/time.Second) {
		return nil, errors.New("interval seconds outside supported range")
	}
	step := time.Duration(rule.Seconds) * time.Second
	anchor := after
	if rule.Anchor != "" {
		parsed, err := time.Parse(time.RFC3339, rule.Anchor)
		if err != nil {
			return nil, fmt.Errorf("invalid anchor RFC3339: %w", err)
		}
		// Schedule cursors use UTC milliseconds. A fractional remainder
		// would otherwise generate the same tick again on resume.
		anchor = parsed.Truncate(time.Millisecond)
	}
	var cur time.Time
	if anchor.After(after) {
		cur = anchor
	} else {
		elapsed := after.Sub(anchor)
		if elapsed == time.Duration(1<<63-1) {
			return nil, errors.New("interval anchor too far in the past")
		}
		cur = after.Add(step - elapsed%step)
	}
	out := make([]TriggerPreview, 0, count)
	for i := 0; i < count; i++ {
		fire := cur.In(loc)
		prev := fire.Add(-step)
		out = append(out, buildPreview(rule, loc, fire, prev))
		cur = cur.Add(step)
	}
	return out, nil
}

// nextCalendarTriggers advances by rule.Seconds/86400 days (or every N days encoded in Seconds/86400, default 1 day)
// continuously from anchor across month boundaries, handling DST safely.
func nextCalendarTriggers(rule ScheduleSpec, loc *time.Location, after time.Time, count int) ([]TriggerPreview, error) {
	if rule.Seconds < 0 || int64(rule.Seconds) > int64((1<<63-1)/time.Second) {
		return nil, errors.New("calendar seconds outside supported range")
	}
	everyDays := 1
	if rule.Seconds >= 86400 {
		everyDays = rule.Seconds / 86400
	}
	anchor := after.In(loc)
	if rule.Anchor != "" {
		if parsed, err := time.Parse(time.RFC3339, rule.Anchor); err == nil {
			anchor = parsed.In(loc)
		} else {
			return nil, fmt.Errorf("invalid calendar anchor: %w", err)
		}
	}
	h, m, s := anchor.Hour(), anchor.Minute(), anchor.Second()
	baseYear, baseMonth, baseDay := anchor.Date()

	// Find first step k >= 0 where fire > after
	daysDiff := int(after.In(loc).Sub(anchor).Hours() / 24)
	k := 0
	if daysDiff > 0 {
		k = daysDiff / everyDays
	}
	for {
		cand := safeLocalDateTime(baseYear, baseMonth, baseDay+k*everyDays, h, m, s, loc)
		if cand.After(after) {
			break
		}
		k++
	}

	out := make([]TriggerPreview, 0, count)
	for i := 0; i < count; i++ {
		fire := safeLocalDateTime(baseYear, baseMonth, baseDay+(k+i)*everyDays, h, m, s, loc)
		prev := safeLocalDateTime(baseYear, baseMonth, baseDay+(k+i-1)*everyDays, h, m, s, loc)
		out = append(out, buildPreview(rule, loc, fire, prev))
	}
	return out, nil
}

// safeLocalDateTime builds a wall-clock time in loc; if the local time falls in a DST spring-forward gap,
// Go's time.Date shifts it cleanly to the first valid instant after the gap.
func safeLocalDateTime(y int, mo time.Month, d, h, m, s int, loc *time.Location) time.Time {
	return time.Date(y, mo, d, h, m, s, 0, loc)
}

func buildPreview(rule ScheduleSpec, loc *time.Location, fire, prevFire time.Time) TriggerPreview {
	var winStart, winEnd time.Time
	y, mo, d := fire.Date()
	todayMidnight := time.Date(y, mo, d, 0, 0, 0, 0, loc)

	switch rule.SelectionWindow {
	case "closed_days":
		py, pm, pd := prevFire.Date()
		winStart = time.Date(py, pm, pd, 0, 0, 0, 0, loc)
		winEnd = todayMidnight
	case "previous_day":
		winStart = todayMidnight.AddDate(0, 0, -1)
		winEnd = todayMidnight
	case "previous_seven_days":
		winStart = todayMidnight.AddDate(0, 0, -7)
		winEnd = todayMidnight
	case "previous_three_days":
		winStart = todayMidnight.AddDate(0, 0, -3)
		winEnd = todayMidnight
	default:
		winStart = prevFire
		winEnd = fire
	}
	return TriggerPreview{
		FireAt:      fire.Format(time.RFC3339),
		FireAtMs:    fire.UTC().UnixMilli(),
		WindowKey:   fmt.Sprintf("%s_%d", winStart.In(loc).Format("20060102T1504"), winEnd.UTC().Unix()),
		WindowStart: winStart.Format(time.RFC3339),
		WindowEnd:   winEnd.Format(time.RFC3339),
		StartMs:     winStart.UTC().UnixMilli(),
		EndMs:       winEnd.UTC().UnixMilli(),
	}
}

type cronMatcher struct {
	min   [60]bool
	hour  [24]bool
	dom   [32]bool
	month [13]bool
	dow   [7]bool
}

func parseCron(expr string) (*cronMatcher, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have 5 fields, got %d", len(fields))
	}
	var cm cronMatcher
	if err := fillCronField(fields[0], 0, 59, cm.min[:]); err != nil {
		return nil, err
	}
	if err := fillCronField(fields[1], 0, 23, cm.hour[:]); err != nil {
		return nil, err
	}
	if err := fillCronField(fields[2], 1, 31, cm.dom[:]); err != nil {
		return nil, err
	}
	if err := fillCronField(fields[3], 1, 12, cm.month[:]); err != nil {
		return nil, err
	}
	if err := fillCronField(fields[4], 0, 6, cm.dow[:]); err != nil {
		return nil, err
	}
	return &cm, nil
}

func fillCronField(spec string, minVal, maxVal int, dst []bool) error {
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" || strings.HasPrefix(part, "/") {
			return errors.New("empty cron field")
		}
		step := 1
		if idx := strings.Index(part, "/"); idx != -1 {
			n, err := strconv.Atoi(part[idx+1:])
			if err != nil || n <= 0 || n > maxVal+1 {
				return fmt.Errorf("invalid cron step %q", part)
			}
			step = n
			part = part[:idx]
		}
		lo, hi := minVal, maxVal
		if part == "*" || part == "" {
			// full range
		} else if idx := strings.Index(part, "-"); idx != -1 {
			a, err1 := strconv.Atoi(part[:idx])
			b, err2 := strconv.Atoi(part[idx+1:])
			if err1 != nil || err2 != nil || a < minVal || b > maxVal || a > b {
				return fmt.Errorf("invalid cron range %q", part)
			}
			lo, hi = a, b
		} else {
			v, err := strconv.Atoi(part)
			if err != nil {
				return fmt.Errorf("invalid cron value %q", part)
			}
			if maxVal == 6 && v == 7 {
				v = 0 // Sunday alias
			}
			if v < minVal || v > maxVal {
				return fmt.Errorf("cron value %d out of range [%d,%d]", v, minVal, maxVal)
			}
			lo, hi = v, v
		}
		for v := lo; v <= hi; v += step {
			dst[v] = true
		}
	}
	return nil
}

func nextCronTriggers(rule ScheduleSpec, loc *time.Location, after time.Time, count int) ([]TriggerPreview, error) {
	cm, err := parseCron(rule.Expr)
	if err != nil {
		return nil, err
	}
	// Start scanning from next minute boundary
	cur := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	// Even a leap day constrained to a weekday can recur decades later.
	// Skip whole nonmatching local days, stopping at offset transitions.
	limit := cur.AddDate(41, 0, 0)
	out := make([]TriggerPreview, 0, count)

	var prevFire time.Time
	for cur.Before(limit) && len(out) < count {
		dateMatches := cm.month[int(cur.Month())] && cm.dom[cur.Day()] && cm.dow[int(cur.Weekday())]
		if !dateMatches || !cm.hour[cur.Hour()] {
			// Truncate(time.Hour) rounds in UTC and skips :00 in fractional zones.
			minutes := 60 - cur.Minute()
			if !dateMatches {
				minutes += (23 - cur.Hour()) * 60
			}
			next := cur.Add(time.Duration(minutes) * time.Minute)
			if _, end := cur.ZoneBounds(); end.After(cur) && end.Before(next) {
				next = end
			}
			cur = next
			continue
		}
		if !cm.min[cur.Minute()] {
			cur = cur.Add(time.Minute)
			continue
		}
		// Suppress the second occurrence even across separate calls/restarts.
		if start, _ := cur.ZoneBounds(); !start.IsZero() {
			_, before := start.Add(-time.Second).Zone()
			_, now := cur.Zone()
			if before > now && cur.Sub(start) < time.Duration(before-now)*time.Second {
				cur = cur.Add(time.Minute)
				continue
			}
		}
		pf := prevFire
		if pf.IsZero() {
			pf = cur.Add(-24 * time.Hour)
		}
		out = append(out, buildPreview(rule, loc, cur, pf))
		prevFire = cur
		cur = cur.Add(time.Minute)
	}
	return out, nil
}
