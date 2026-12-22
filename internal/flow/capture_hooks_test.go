package flow_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/ACnoway/duobei/internal/flow"
)

func TestCaptureHooksRequireVisibleVersionedReferences(t *testing.T) {
	const binding = `"hooks":{"pre":{"id":"prepare","rev":1}}`
	step := flow.StepSpec{ID: "backup", Op: "capture", RunnerID: "node", TargetID: "repo"}
	makeSpec := func(fields string) flow.FlowSpec {
		st := step
		st.Config = json.RawMessage(`{"paths":["/source"],` + fields + `}`)
		return flow.FlowSpec{Name: "backup", Steps: []flow.StepSpec{st}}
	}
	for _, fields := range []string{
		`"hooks":{"pre":{"id":"prepare","rev":1,"body":"inline"}}`,
		`"hooks":{"pre":{"id":"prepare","rev":0}}`,
		`"hooks":{"pre":{"ID":"prepare","rev":1}}`,
		`"hooks":{"other":{"id":"prepare","rev":1}}`,
		`"Hooks":{"pre":{"id":"prepare","rev":1}}`,
		binding + `,"hooks":{}`,
		binding + `,"consistency":"maintenance"`,
	} {
		if _, err := flow.Compile(makeSpec(fields)); err == nil {
			t.Errorf("accepted %s", fields)
		}
	}
	spec := makeSpec(binding)
	multi := makeSpec(binding)
	multi.Steps = append(multi.Steps, flow.StepSpec{ID: "verify", Op: "verify", RunnerID: "node", SourceID: "repo"})
	if _, err := flow.Compile(multi); err == nil {
		t.Fatal("multi-step flow accepted script")
	}
	tpl, err := flow.ExportSecretFreeTemplate(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	var cfg flow.CaptureConfig
	if err := json.Unmarshal(tpl.Spec.Steps[0].Config, &cfg); err != nil || cfg.Hooks != nil || len(cfg.Paths) != 1 {
		t.Fatalf("unexpected template config: %s", tpl.Spec.Steps[0].Config)
	}
	for _, fields := range []string{binding, `"HOOKS":{"pre":{"id":"prepare","rev":1}}`} {
		tpl.Spec = makeSpec(fields)
		if _, _, err := flow.ImportFlowTemplate(*tpl, nil); !errors.Is(err, flow.ErrInvalidHook) {
			t.Fatalf("template did not reject bindings: %v", err)
		}
	}
}
