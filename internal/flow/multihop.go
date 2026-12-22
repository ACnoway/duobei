package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/ACnoway/duobei/internal/store"
)

var (
	ErrTemplateContainsSecret = errors.New("flow template must not contain secret values")
	ErrTemplateUnbound        = errors.New("flow template placeholder is missing a binding")
	ErrIncompatibleHopSource  = errors.New("multi-hop replicate step sourceId does not match upstream targetId")
)

// MultiHopAnalysis summarizes multi-hop topology, fan-in convergence, and direct-upload flags.
type MultiHopAnalysis struct {
	MaxHopDepth      int            `json:"maxHopDepth"`
	StepDepth        map[string]int `json:"stepDepth"`
	HasDirectUpload  bool           `json:"hasDirectUpload"`
	ConvergeSteps    []string       `json:"convergeSteps"`
	TopologicalOrder []string       `json:"topologicalOrder"`
}

// AnalyzeMultiHop validates multi-hop type/data-flow constraints on an already-compiled flow:
//   - If a replicate step depends on an upstream capture/replicate step, checks repo continuity
//     (when upstream produces a single target repo, downstream sourceId must match it unless fan-in).
//   - Rejects implicit plaintext downgrade across hops (encrypted upstream -> tar_zst without allowPlaintext).
//   - Computes exact hop depth per step and identifies direct-upload & converge steps.
func AnalyzeMultiHop(compiled *CompiledFlow) (*MultiHopAnalysis, error) {
	byID := make(map[string]StepSpec, len(compiled.Spec.Steps))
	for _, st := range compiled.Spec.Steps {
		byID[st.ID] = st
	}

	depth := make(map[string]int, len(compiled.Spec.Steps))
	maxDepth := 0
	var converge []string
	hasDirectUpload := false

	for _, id := range compiled.Order {
		st := byID[id]
		d := 1
		var upTargets []string
		upstreamEncrypted := false
		for _, req := range st.Requires {
			if depth[req]+1 > d {
				d = depth[req] + 1
			}
			up := byID[req]
			if up.TargetID != "" {
				upTargets = append(upTargets, up.TargetID)
			}
			if isStepEncrypted(up) {
				upstreamEncrypted = true
			}
		}
		depth[id] = d
		if d > maxDepth {
			maxDepth = d
		}
		if len(st.Requires) >= 2 {
			converge = append(converge, id)
		}

		// Direct upload capture mode detection
		var cfg map[string]any
		_ = json.Unmarshal(st.Config, &cfg)
		if st.Op == "capture" {
			if mode, _ := cfg["uploadMode"].(string); mode == "direct_upload" {
				hasDirectUpload = true
			}
		}

		// Multi-hop replicate source continuity & encryption downgrade guard
		if st.Op == "replicate" && len(upTargets) == 1 && st.SourceID != "" && st.SourceID != upTargets[0] {
			return nil, &ValidationError{
				Code:    "HOP_SOURCE_MISMATCH",
				Message: fmt.Sprintf("多级复制步骤 %s 的源仓库(%s)与直接上游产物目标(%s)不一致", st.ID, st.SourceID, upTargets[0]),
				Field:   "sourceId",
				StepID:  st.ID,
			}
		}
		if st.Op == "replicate" && upstreamEncrypted {
			if fmtStr, _ := cfg["format"].(string); fmtStr == "tar_zst" {
				allowPlain, _ := cfg["allowPlaintext"].(bool)
				if !allowPlain {
					return nil, &ValidationError{
						Code:    "ENCRYPTION_DOWNGRADE_DENIED",
						Message: fmt.Sprintf("步骤 %s 禁止将上游加密副本自动降级为明文 tar_zst", st.ID),
						Field:   "config.format",
						StepID:  st.ID,
					}
				}
			}
		}
	}

	sort.Strings(converge)
	if converge == nil {
		converge = []string{}
	}
	return &MultiHopAnalysis{
		MaxHopDepth:      maxDepth,
		StepDepth:        depth,
		HasDirectUpload:  hasDirectUpload,
		ConvergeSteps:    converge,
		TopologicalOrder: compiled.Order,
	}, nil
}

func isStepEncrypted(st StepSpec) bool {
	if st.Op == "capture" {
		return true // Restic repositories are encrypted by default
	}
	var cfg map[string]any
	_ = json.Unmarshal(st.Config, &cfg)
	if f, _ := cfg["format"].(string); f == "tar_zst" {
		return false
	}
	return true
}

// PartialRetryPlan describes which steps to skip (already succeeded upstream) and which
// steps to run when retrying a failed step inside a multi-hop DAG.
type PartialRetryPlan struct {
	FailedStepID string   `json:"failedStepId"`
	SkippedSteps []string `json:"skippedSteps"`
	StepsToRun   []string `json:"stepsToRun"`
}

// PlanPartialRetry computes the minimal downstream execution subset starting at failedStepID
// so retrying hop 2 or hop 3 NEVER re-executes already-succeeded upstream capture/replicate steps.
func PlanPartialRetry(compiled *CompiledFlow, completedSteps map[string]bool, failedStepID string) (*PartialRetryPlan, error) {
	byID := make(map[string]StepSpec, len(compiled.Spec.Steps))
	dependents := make(map[string][]string, len(compiled.Spec.Steps))
	for _, st := range compiled.Spec.Steps {
		byID[st.ID] = st
		for _, req := range st.Requires {
			dependents[req] = append(dependents[req], st.ID)
		}
	}
	if _, ok := byID[failedStepID]; !ok {
		return nil, fmt.Errorf("unknown step %q", failedStepID)
	}

	// Collect failedStepID and all transitive downstream dependents
	needRun := map[string]bool{failedStepID: true}
	queue := []string{failedStepID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, nxt := range dependents[cur] {
			if !needRun[nxt] {
				needRun[nxt] = true
				queue = append(queue, nxt)
			}
		}
	}

	var toRun, skipped []string
	for _, id := range compiled.Order {
		if needRun[id] {
			toRun = append(toRun, id)
		} else if completedSteps[id] {
			skipped = append(skipped, id)
		}
	}
	if toRun == nil {
		toRun = []string{}
	}
	if skipped == nil {
		skipped = []string{}
	}
	return &PartialRetryPlan{
		FailedStepID: failedStepID,
		SkippedSteps: skipped,
		StepsToRun:   toRun,
	}, nil
}

// --- Secret-Free Template Export & Import ---

type FlowTemplate struct {
	Schema       int      `json:"schema"`
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	Placeholders []string `json:"placeholders"`
	Spec         FlowSpec `json:"spec"`
}

var forbiddenSecretKeys = []string{
	"password", "passphrase", "secret", "token", "privatekey", "private_key",
	"apikey", "api_key", "accesskey", "secretkey", "credential", "htpasswd", "agekey",
}

// ExportSecretFreeTemplate converts a FlowSpec into a portable template by replacing concrete
// node/repo IDs with named placeholders and stripping any secret/credential keys from configs.
func ExportSecretFreeTemplate(spec FlowSpec, description string) (*FlowTemplate, error) {
	compiled, err := Compile(spec)
	if err != nil {
		return nil, err
	}
	if _, err := AnalyzeMultiHop(compiled); err != nil {
		return nil, err
	}

	nodeMap := make(map[string]string)
	repoMap := make(map[string]string)
	var placeholders []string

	mapPlaceholder := func(m map[string]string, prefix, concrete string) string {
		if concrete == "" {
			return ""
		}
		if strings.HasPrefix(concrete, "{{") && strings.HasSuffix(concrete, "}}") {
			return concrete
		}
		if p, ok := m[concrete]; ok {
			return p
		}
		name := fmt.Sprintf("{{%s_%d}}", prefix, len(m)+1)
		m[concrete] = name
		placeholders = append(placeholders, name)
		return name
	}

	cleanSpec := compiled.Spec
	cleanSpec.Steps = make([]StepSpec, len(compiled.Spec.Steps))
	for i, st := range compiled.Spec.Steps {
		cp := st
		cp.RunnerID = mapPlaceholder(nodeMap, "node", st.RunnerID)
		cp.SourceID = mapPlaceholder(repoMap, "repo", st.SourceID)
		cp.TargetID = mapPlaceholder(repoMap, "repo", st.TargetID)

		var raw any
		if len(st.Config) > 0 && json.Unmarshal(st.Config, &raw) == nil {
			// Script bindings are local authorizations, never portable template data.
			if fields, ok := raw.(map[string]any); ok {
				for key := range fields {
					if strings.EqualFold(key, "hooks") {
						delete(fields, key)
					}
				}
			}
			sanitized := stripSecretKeys(raw)
			b, _ := json.Marshal(sanitized)
			cp.Config = b
		}
		cleanSpec.Steps[i] = cp
	}

	sort.Strings(placeholders)
	if placeholders == nil {
		placeholders = []string{}
	}
	return &FlowTemplate{
		Schema:       1,
		Name:         cleanSpec.Name,
		Description:  description,
		Placeholders: placeholders,
		Spec:         cleanSpec,
	}, nil
}

// ImportFlowTemplate binds placeholders in a FlowTemplate to concrete node/repo IDs,
// verifies zero embedded secrets, compiles the DAG, and validates multi-hop rules.
func ImportFlowTemplate(tpl FlowTemplate, bindings map[string]string) (*CompiledFlow, *MultiHopAnalysis, error) {
	// Reject any template that attempts to smuggle secrets inside config
	if containsSecretKey(tpl.Spec) {
		return nil, nil, ErrTemplateContainsSecret
	}

	bound := tpl.Spec
	bound.Steps = make([]StepSpec, len(tpl.Spec.Steps))
	resolve := func(val string) (string, error) {
		if val == "" {
			return "", nil
		}
		if strings.HasPrefix(val, "{{") && strings.HasSuffix(val, "}}") {
			if target, ok := bindings[val]; ok && strings.TrimSpace(target) != "" {
				return target, nil
			}
			// Also allow bare key without braces
			bare := strings.TrimSuffix(strings.TrimPrefix(val, "{{"), "}}")
			if target, ok := bindings[bare]; ok && strings.TrimSpace(target) != "" {
				return target, nil
			}
			return "", fmt.Errorf("%w: %s", ErrTemplateUnbound, val)
		}
		return val, nil
	}

	for i, st := range tpl.Spec.Steps {
		var fields map[string]json.RawMessage
		if len(st.Config) > 0 && json.Unmarshal(st.Config, &fields) == nil {
			for key := range fields {
				if strings.EqualFold(key, "hooks") {
					return nil, nil, ErrInvalidHook
				}
			}
		}
		cp := st
		var err error
		if cp.RunnerID, err = resolve(st.RunnerID); err != nil {
			return nil, nil, err
		}
		if cp.SourceID, err = resolve(st.SourceID); err != nil {
			return nil, nil, err
		}
		if cp.TargetID, err = resolve(st.TargetID); err != nil {
			return nil, nil, err
		}
		bound.Steps[i] = cp
	}

	compiled, err := Compile(bound)
	if err != nil {
		return nil, nil, err
	}
	analysis, err := AnalyzeMultiHop(compiled)
	if err != nil {
		return nil, nil, err
	}
	return compiled, analysis, nil
}

func stripSecretKeys(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			if isSecretFieldName(k) {
				continue
			}
			out[k] = stripSecretKeys(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, item := range tv {
			out[i] = stripSecretKeys(item)
		}
		return out
	default:
		return v
	}
}

func containsSecretKey(spec FlowSpec) bool {
	for _, st := range spec.Steps {
		var raw any
		if len(st.Config) > 0 && json.Unmarshal(st.Config, &raw) == nil {
			if walkHasSecretKey(raw) {
				return true
			}
		}
	}
	return false
}

func walkHasSecretKey(v any) bool {
	switch tv := v.(type) {
	case map[string]any:
		for k, val := range tv {
			if isSecretFieldName(k) {
				return true
			}
			if walkHasSecretKey(val) {
				return true
			}
		}
	case []any:
		for _, item := range tv {
			if walkHasSecretKey(item) {
				return true
			}
		}
	}
	return false
}

func isSecretFieldName(k string) bool {
	lower := strings.ToLower(strings.TrimSpace(k))
	for _, bad := range forbiddenSecretKeys {
		if strings.Contains(lower, bad) {
			return true
		}
	}
	return false
}

// --- Read-Only Historical Run Replay ---

type HistoricalAttempt struct {
	ID         string          `json:"id"`
	StepID     string          `json:"stepId"`
	AttemptNo  int             `json:"attemptNo"`
	RunnerID   string          `json:"runnerId"`
	State      string          `json:"state"`
	ResultJSON json.RawMessage `json:"result,omitempty"`
}

type RunReplay struct {
	ReadOnly         bool                `json:"readOnly"`
	RunID            string              `json:"runId"`
	FlowID           string              `json:"flowId"`
	FlowName         string              `json:"flowName"`
	PinnedFlowRev    int                 `json:"pinnedFlowRev"`
	CurrentActiveRev int                 `json:"currentActiveRev"`
	ConfigDrifted    bool                `json:"configDrifted"`
	Digest           string              `json:"digest"`
	TriggerKey       string              `json:"triggerKey"`
	State            string              `json:"state"`
	StartedAt        int64               `json:"startedAt"`
	FinishedAt       *int64              `json:"finishedAt,omitempty"`
	HistoricalSteps  []StepSpec          `json:"historicalSteps"`
	Attempts         []HistoricalAttempt `json:"attempts"`
}

// BuildRunReplay reconstructs an immutable read-only replay of a historical run strictly
// from its pinned (flow_id, rev) version snapshot — never using current flow config.
func BuildRunReplay(ctx context.Context, db *store.DB, runID, ownerID string) (*RunReplay, error) {
	var (
		flowID, flowName, triggerKey, state, digest string
		pinnedRev, activeRev                        int
		startedAt                                   int64
		finishedAt                                  sql.NullInt64
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT r.flow_id, f.name, r.rev, COALESCE(f.active_rev, 0), fv.digest,
		       r.trigger_key, r.state, r.started_at, r.finished_at
		FROM flow_runs r
		JOIN flows f ON f.id = r.flow_id
		JOIN flow_versions fv ON fv.flow_id = r.flow_id AND fv.rev = r.rev
		WHERE r.id = ? AND f.owner_id = ?
	`, runID, ownerID).Scan(
		&flowID, &flowName, &pinnedRev, &activeRev, &digest,
		&triggerKey, &state, &startedAt, &finishedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	// Load historical steps pinned to (flowID, pinnedRev) — buffer rows before inner queries!
	stepRows, err := db.SQL.QueryContext(ctx, `
		SELECT step_id, op, runner_id, COALESCE(source_id,''), COALESCE(target_id,''), config_json
		FROM flow_steps
		WHERE flow_id=? AND rev=?
		ORDER BY step_id ASC
	`, flowID, pinnedRev)
	if err != nil {
		return nil, err
	}
	var steps []StepSpec
	for stepRows.Next() {
		var st StepSpec
		var cfgStr string
		if err := stepRows.Scan(&st.ID, &st.Op, &st.RunnerID, &st.SourceID, &st.TargetID, &cfgStr); err != nil {
			_ = stepRows.Close()
			return nil, err
		}
		st.Config = json.RawMessage(cfgStr)
		st.Requires = []string{}
		steps = append(steps, st)
	}
	_ = stepRows.Close()

	// Load historical dependencies for (flowID, pinnedRev)
	depRows, err := db.SQL.QueryContext(ctx, `
		SELECT step_id, requires_id FROM step_dependencies WHERE flow_id=? AND rev=?
	`, flowID, pinnedRev)
	if err != nil {
		return nil, err
	}
	depsByStep := make(map[string][]string)
	for depRows.Next() {
		var sid, req string
		if depRows.Scan(&sid, &req) == nil {
			depsByStep[sid] = append(depsByStep[sid], req)
		}
	}
	_ = depRows.Close()

	// Load historical schedules for (flowID, pinnedRev)
	schedRows, err := db.SQL.QueryContext(ctx, `
		SELECT step_id, rule_json FROM step_schedules WHERE flow_id=? AND rev=?
	`, flowID, pinnedRev)
	if err != nil {
		return nil, err
	}
	schedByStep := make(map[string]ScheduleSpec)
	for schedRows.Next() {
		var sid, rj string
		if schedRows.Scan(&sid, &rj) == nil {
			var sc ScheduleSpec
			_ = json.Unmarshal([]byte(rj), &sc)
			schedByStep[sid] = sc
		}
	}
	_ = schedRows.Close()

	for i := range steps {
		if d := depsByStep[steps[i].ID]; len(d) > 0 {
			sort.Strings(d)
			steps[i].Requires = d
		}
		if sc, ok := schedByStep[steps[i].ID]; ok {
			steps[i].Schedule = sc
		}
	}

	// Load attempts recorded during this historical run via step_runs -> attempts
	attRows, err := db.SQL.QueryContext(ctx, `
		SELECT a.id, sr.step_id, a.attempt_no, a.node_id, a.state, COALESCE(a.result_json,'{}')
		FROM attempts a
		JOIN step_runs sr ON sr.id = a.step_run_id
		WHERE sr.run_id=?
		ORDER BY sr.step_id ASC, a.attempt_no ASC
	`, runID)
	if err != nil {
		return nil, err
	}
	attempts := []HistoricalAttempt{}
	for attRows.Next() {
		var a HistoricalAttempt
		var resStr string
		if attRows.Scan(&a.ID, &a.StepID, &a.AttemptNo, &a.RunnerID, &a.State, &resStr) == nil {
			a.ResultJSON = json.RawMessage(resStr)
			attempts = append(attempts, a)
		}
	}
	_ = attRows.Close()

	replay := &RunReplay{
		ReadOnly:         true,
		RunID:            runID,
		FlowID:           flowID,
		FlowName:         flowName,
		PinnedFlowRev:    pinnedRev,
		CurrentActiveRev: activeRev,
		ConfigDrifted:    activeRev != pinnedRev,
		Digest:           digest,
		TriggerKey:       triggerKey,
		State:            state,
		StartedAt:        startedAt,
		HistoricalSteps:  steps,
		Attempts:         attempts,
	}
	if finishedAt.Valid {
		v := finishedAt.Int64
		replay.FinishedAt = &v
	}
	return replay, nil
}
