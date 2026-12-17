package flow_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ACnoway/duobei/internal/flow"
)

func TestCompileDAGAndRejectCycles(t *testing.T) {
	valid := flow.FlowSpec{
		Name: "site-backup",
		Steps: []flow.StepSpec{
			{
				ID: "capture", Op: "capture", RunnerID: "n1", TargetID: "r1",
				Config: json.RawMessage(`{"paths":["/srv/site"]}`),
			},
			{
				ID: "daily", Op: "replicate", RunnerID: "n1", SourceID: "r1", TargetID: "r2",
				Requires: []string{"capture"},
				Config:   json.RawMessage(`{"obligation":"every"}`),
				Schedule: flow.ScheduleSpec{Trigger: "cron", Expr: "0 1 * * *", Select: "all"},
			},
			{
				ID: "verify", Op: "verify", RunnerID: "n1", SourceID: "r2",
				Requires: []string{"daily"},
			},
		},
	}
	res, err := flow.Compile(valid)
	if err != nil {
		t.Fatalf("expected valid flow, got: %v", err)
	}
	if len(res.Order) != 3 || res.Order[0] != "capture" || res.Order[2] != "verify" {
		t.Fatalf("unexpected topological order: %v", res.Order)
	}

	// Cycle detection
	cyclic := flow.FlowSpec{
		Name: "cyclic",
		Steps: []flow.StepSpec{
			{ID: "a", Op: "verify", RunnerID: "n1", Requires: []string{"b"}},
			{ID: "b", Op: "verify", RunnerID: "n1", Requires: []string{"a"}},
		},
	}
	_, err = flow.Compile(cyclic)
	var ve *flow.ValidationError
	if !errors.As(err, &ve) || ve.Code != "CYCLE_DETECTED" {
		t.Fatalf("expected CYCLE_DETECTED, got %v", err)
	}

	// Selection conflict: obligation=every + select=latest_in_window
	conflict := flow.FlowSpec{
		Name: "conflict",
		Steps: []flow.StepSpec{
			{
				ID: "weekly", Op: "replicate", RunnerID: "n1", SourceID: "r1", TargetID: "r2",
				Config:   json.RawMessage(`{"obligation":"every"}`),
				Schedule: flow.ScheduleSpec{Trigger: "cron", Select: "latest_in_window"},
			},
		},
	}
	_, err = flow.Compile(conflict)
	if !errors.As(err, &ve) || ve.Code != "SELECTION_CONFLICT" {
		t.Fatalf("expected SELECTION_CONFLICT, got %v", err)
	}
}
