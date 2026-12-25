package flow

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/hooks"
	"github.com/ACnoway/duobei/internal/store"
)

type ValidationError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
	StepID  string `json:"stepId,omitempty"`
}

func (e *ValidationError) Error() string {
	return e.Message
}

const MaxCopyRetries = 3

type Defaults struct {
	CopyRetries int    `json:"copyRetries,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
	Missed      string `json:"missed,omitempty"`
	Retries     int    `json:"retries,omitempty"`
}

type ScheduleSpec struct {
	Trigger         string `json:"trigger"` // manual, on_success, interval, calendar, cron
	Seconds         int    `json:"seconds,omitempty"`
	Expr            string `json:"expr,omitempty"`
	Anchor          string `json:"anchor,omitempty"`
	SelectionWindow string `json:"selectionWindow,omitempty"`
	Select          string `json:"select,omitempty"` // all, last_per_day, latest_in_window, explicit
}

type CaptureConfig struct {
	Hooks             map[string]HookRef       `json:"hooks,omitempty"`
	Paths             []string                 `json:"paths"`
	Excludes          []string                 `json:"excludes,omitempty"`
	SQLite            []string                 `json:"sqlite,omitempty"`
	Consistency       string                   `json:"consistency,omitempty"` // online | maintenance
	MaintenanceWindow *hooks.MaintenanceWindow `json:"maintenanceWindow,omitempty"`
}

type StepSpec struct {
	ID       string          `json:"id"`
	Op       string          `json:"op"` // capture, replicate, verify, evict
	RunnerID string          `json:"runnerId"`
	SourceID string          `json:"sourceId,omitempty"`
	TargetID string          `json:"targetId,omitempty"`
	Requires []string        `json:"requires"`
	Config   json.RawMessage `json:"config"`
	Schedule ScheduleSpec    `json:"schedule"`
}

type FlowSpec struct {
	Schema   int        `json:"schema"`
	Name     string     `json:"name"`
	Defaults Defaults   `json:"defaults,omitempty"`
	Steps    []StepSpec `json:"steps"`
}

type CompiledFlow struct {
	Spec   FlowSpec
	Order  []string
	Digest string
}

// Compile validates DAG topology (rejecting self-loops, unknown deps, cycles), step semantics,
// and computes a deterministic SHA-256 digest of the normalized execution plan.
func Compile(spec FlowSpec) (*CompiledFlow, error) {
	spec.Name = strings.TrimSpace(spec.Name)
	if spec.Name == "" {
		return nil, &ValidationError{Code: "INVALID_NAME", Message: "流程名称不能为空", Field: "name"}
	}
	if len(spec.Steps) == 0 {
		return nil, &ValidationError{Code: "EMPTY_STEPS", Message: "流程至少包含一个步骤", Field: "steps"}
	}
	if spec.Schema == 0 {
		spec.Schema = 1
	}
	if spec.Defaults.CopyRetries < 0 || spec.Defaults.CopyRetries > MaxCopyRetries {
		return nil, &ValidationError{Code: "INVALID_COPY_RETRIES", Message: "复制失败自动重试次数须为 0 到 3", Field: "defaults.copyRetries"}
	}
	if spec.Defaults.Timezone == "" {
		spec.Defaults.Timezone = "Asia/Shanghai"
	}
	if _, err := ParseTimezone(spec.Defaults.Timezone); err != nil {
		return nil, &ValidationError{Code: "INVALID_TIMEZONE", Message: "无效的 IANA 时区", Field: "defaults.timezone"}
	}

	stepByID := make(map[string]StepSpec, len(spec.Steps))
	inDegree := make(map[string]int, len(spec.Steps))
	adj := make(map[string][]string, len(spec.Steps))

	for i := range spec.Steps {
		st := &spec.Steps[i]
		st.ID = strings.TrimSpace(st.ID)
		if st.ID == "" {
			return nil, &ValidationError{Code: "INVALID_STEP_ID", Message: "步骤 ID 不能为空", Field: fmt.Sprintf("steps[%d].id", i)}
		}
		if _, dup := stepByID[st.ID]; dup {
			return nil, &ValidationError{Code: "DUPLICATE_STEP", Message: fmt.Sprintf("重复的步骤 ID: %s", st.ID), Field: fmt.Sprintf("steps[%d].id", i), StepID: st.ID}
		}
		switch st.Op {
		case "capture", "replicate", "verify", "evict":
		default:
			return nil, &ValidationError{Code: "INVALID_OP", Message: fmt.Sprintf("不支持的步骤类型: %s", st.Op), Field: fmt.Sprintf("steps[%d].op", i), StepID: st.ID}
		}
		if strings.TrimSpace(st.RunnerID) == "" {
			return nil, &ValidationError{Code: "MISSING_RUNNER", Message: "必须指定执行节点 runnerId", Field: fmt.Sprintf("steps[%d].runnerId", i), StepID: st.ID}
		}
		bindings, err := visibleHooks(st.Config)
		if err != nil {
			return nil, &ValidationError{Code: "INVALID_CONFIG", Message: "步骤配置无效，脚本仅可提交阶段、编号和版本", StepID: st.ID}
		}
		if len(bindings) != 0 && (st.Op != "capture" || len(spec.Steps) != 1) {
			return nil, &ValidationError{Code: "INVALID_HOOK", Message: "脚本仅支持单步本机在线备份", StepID: st.ID}
		}
		if st.Op == "capture" {
			if strings.TrimSpace(st.TargetID) == "" {
				return nil, &ValidationError{Code: "MISSING_TARGET", Message: "采集步骤必须指定目标仓库 targetId", Field: fmt.Sprintf("steps[%d].targetId", i), StepID: st.ID}
			}
			var cfg CaptureConfig
			if err := json.Unmarshal(st.Config, &cfg); err != nil {
				return nil, &ValidationError{Code: "INVALID_CONFIG", Message: "采集配置 JSON 无效", Field: fmt.Sprintf("steps[%d].config", i), StepID: st.ID}
			}
			if !maps.Equal(cfg.Hooks, bindings) {
				return nil, &ValidationError{Code: "INVALID_HOOK", Message: "脚本配置重复，请仅提交一个 hooks 字段", StepID: st.ID}
			}
			if len(cfg.Hooks) > 0 && (cfg.MaintenanceWindow != nil || (cfg.Consistency != "" && cfg.Consistency != "online")) {
				return nil, &ValidationError{Code: "INVALID_HOOK", Message: "维护窗口暂不支持任务脚本", StepID: st.ID}
			}
			if len(cfg.Paths) == 0 {
				return nil, &ValidationError{Code: "EMPTY_PATHS", Message: "采集步骤至少选择一个源目录", Field: fmt.Sprintf("steps[%d].config.paths", i), StepID: st.ID}
			}
		}
		if st.Op == "replicate" {
			if st.SourceID == "" || st.TargetID == "" {
				return nil, &ValidationError{Code: "MISSING_REPO", Message: "复制步骤必须同时指定源仓库和目标仓库", Field: fmt.Sprintf("steps[%d]", i), StepID: st.ID}
			}
			if st.SourceID == st.TargetID {
				return nil, &ValidationError{Code: "REPO_SELF_COPY", Message: "源仓库与目标仓库不能相同", Field: fmt.Sprintf("steps[%d].targetId", i), StepID: st.ID}
			}
			var rawCfg map[string]any
			if len(st.Config) > 0 {
				_ = json.Unmarshal(st.Config, &rawCfg)
			}
			if rawCfg["obligation"] == "every" && st.Schedule.Select != "" && st.Schedule.Select != "all" {
				return nil, &ValidationError{
					Code:    "SELECTION_CONFLICT",
					Message: "每批必达不能与抽样选版同时使用，请改为全部待传(all)或仅对选中批次必达(selected)。",
					Field:   fmt.Sprintf("steps[%d].config.obligation", i),
					StepID:  st.ID,
				}
			}
		}
		if st.Schedule.Trigger == "" {
			st.Schedule.Trigger = "manual"
		}
		if _, err := NextTriggers(st.Schedule, spec.Defaults.Timezone, time.Now(), 1); err != nil {
			return nil, &ValidationError{Code: "INVALID_SCHEDULE", Message: err.Error(), Field: fmt.Sprintf("steps[%d].schedule", i), StepID: st.ID}
		}
		if st.Requires == nil {
			st.Requires = []string{}
		}
		if len(st.Config) == 0 {
			st.Config = json.RawMessage(`{}`)
		}
		stepByID[st.ID] = *st
		inDegree[st.ID] = 0
	}

	// Build DAG edges and check for self-loops / missing dependencies.
	for i, st := range spec.Steps {
		seenReq := make(map[string]struct{}, len(st.Requires))
		for _, req := range st.Requires {
			if req == st.ID {
				return nil, &ValidationError{Code: "SELF_DEPENDENCY", Message: fmt.Sprintf("步骤 %s 不能依赖自身", st.ID), Field: fmt.Sprintf("steps[%d].requires", i), StepID: st.ID}
			}
			if _, ok := stepByID[req]; !ok {
				return nil, &ValidationError{Code: "UNKNOWN_DEPENDENCY", Message: fmt.Sprintf("步骤 %s 依赖了不存在的步骤 %s", st.ID, req), Field: fmt.Sprintf("steps[%d].requires", i), StepID: st.ID}
			}
			if _, dup := seenReq[req]; dup {
				continue
			}
			seenReq[req] = struct{}{}
			adj[req] = append(adj[req], st.ID)
			inDegree[st.ID]++
		}
	}

	// Kahn's topological sort
	var queue []string
	for id, deg := range inDegree {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)

	var order []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		order = append(order, cur)
		nexts := adj[cur]
		sort.Strings(nexts)
		for _, nxt := range nexts {
			inDegree[nxt]--
			if inDegree[nxt] == 0 {
				queue = append(queue, nxt)
			}
		}
	}
	if len(order) != len(spec.Steps) {
		var cyclic []string
		for id, deg := range inDegree {
			if deg > 0 {
				cyclic = append(cyclic, id)
			}
		}
		sort.Strings(cyclic)
		return nil, &ValidationError{
			Code:    "CYCLE_DETECTED",
			Message: fmt.Sprintf("流程依赖存在环路: %s", strings.Join(cyclic, ", ")),
			Field:   "steps",
			StepID:  cyclic[0],
		}
	}

	// Deterministic digest over canonical JSON
	canonical, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	return &CompiledFlow{
		Spec:   spec,
		Order:  order,
		Digest: hex.EncodeToString(sum[:]),
	}, nil
}

// PublishFlow creates or updates a flow, publishing a new immutable flow_version inside one transaction.
func PublishFlow(ctx context.Context, db *store.DB, flowID, ownerID string, expectedRev int, compiled *CompiledFlow) (*store.Flow, int, error) {
	var newRev int
	var outFlow store.Flow
	now := store.NowMillis()

	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := compiled.CheckHooks(ctx, tx, ownerID); err != nil {
			return err
		}
		if flowID == "" {
			flowID = store.NewID("flw")
			newRev = 1
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO flows(id, owner_id, name, enabled, active_rev) VALUES(?,?,?,0,NULL)
			`, flowID, ownerID, compiled.Spec.Name); err != nil {
				return err
			}
		} else {
			var curOwner string
			var curRev sql.NullInt64
			err := tx.QueryRowContext(ctx, `SELECT owner_id, active_rev FROM flows WHERE id=?`, flowID).Scan(&curOwner, &curRev)
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrNotFound
			}
			if err != nil {
				return err
			}
			if curOwner != ownerID {
				return errors.New("forbidden")
			}
			if expectedRev > 0 && int(curRev.Int64) != expectedRev {
				return fmt.Errorf("%w: expected rev %d, current rev %d", store.ErrConflict, expectedRev, curRev.Int64)
			}
			newRev = int(curRev.Int64) + 1
			if _, err := tx.ExecContext(ctx, `UPDATE flows SET name=? WHERE id=?`, compiled.Spec.Name, flowID); err != nil {
				return err
			}
		}

		defaults, err := json.Marshal(compiled.Spec.Defaults)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flow_versions(flow_id, rev, digest, created_at, author_id, defaults_json) VALUES(?,?,?,?,?,?)
		`, flowID, newRev, compiled.Digest, now, ownerID, string(defaults)); err != nil {
			return err
		}

		for _, st := range compiled.Spec.Steps {
			var src, tgt sql.NullString
			if st.SourceID != "" {
				src = sql.NullString{String: st.SourceID, Valid: true}
			}
			if st.TargetID != "" {
				tgt = sql.NullString{String: st.TargetID, Valid: true}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO flow_steps(flow_id, rev, step_id, op, runner_id, source_id, target_id, config_json)
				VALUES(?,?,?,?,?,?,?,?)
			`, flowID, newRev, st.ID, st.Op, st.RunnerID, src, tgt, string(st.Config)); err != nil {
				return err
			}
			schedBytes, _ := json.Marshal(st.Schedule)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO step_schedules(flow_id, rev, step_id, rule_json, next_at, cursor_at)
				VALUES(?,?,?,?,NULL,NULL)
			`, flowID, newRev, st.ID, string(schedBytes)); err != nil {
				return err
			}
		}

		for _, st := range compiled.Spec.Steps {
			for _, req := range st.Requires {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO step_dependencies(flow_id, rev, step_id, requires_id) VALUES(?,?,?,?)
				`, flowID, newRev, st.ID, req); err != nil {
					return err
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `UPDATE step_schedules SET next_at=NULL WHERE flow_id=? AND next_at IS NOT NULL`, flowID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE flows SET active_rev=?, enabled=0 WHERE id=?`, newRev, flowID); err != nil {
			return err
		}

		outFlow = store.Flow{
			ID:        flowID,
			OwnerID:   ownerID,
			Name:      compiled.Spec.Name,
			Enabled:   false,
			ActiveRev: newRev,
			Defaults:  defaults,
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return &outFlow, newRev, nil
}
