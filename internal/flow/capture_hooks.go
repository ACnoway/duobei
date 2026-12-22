package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// HookRef is pinned on publication. Never resolve an active revision at execution time.
type HookRef struct {
	ID  string `json:"id"`
	Rev int    `json:"rev"`
}

func (r *HookRef) UnmarshalJSON(b []byte) error {
	var fields map[string]json.RawMessage
	var ref HookRef
	if json.Unmarshal(b, &fields) != nil || len(fields) != 2 ||
		json.Unmarshal(fields["id"], &ref.ID) != nil || strings.TrimSpace(ref.ID) == "" ||
		json.Unmarshal(fields["rev"], &ref.Rev) != nil || ref.Rev < 1 {
		return ErrInvalidHook
	}
	*r = ref
	return nil
}

// Match the editor's case-sensitive keys and last-key-wins JSON semantics.
// Go's struct decoder can otherwise merge bindings from duplicate fields.
func visibleHooks(config json.RawMessage) (map[string]HookRef, error) {
	if len(config) == 0 {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(config, &fields); err != nil {
		return nil, err
	}
	for key := range fields {
		if key != "hooks" && strings.EqualFold(key, "hooks") {
			return nil, ErrInvalidHook
		}
	}
	var refs map[string]HookRef
	if raw, ok := fields["hooks"]; ok {
		if err := json.Unmarshal(raw, &refs); err != nil {
			return nil, err
		}
	}
	for phase := range refs {
		if !validHookPhase(phase) {
			return nil, ErrInvalidHook
		}
	}
	return refs, nil
}

func validHookPhase(phase string) bool {
	return phase == "pre" || phase == "post_success" || phase == "finally"
}

var ErrInvalidHook = errors.New("请核对脚本的设备、执行时机和版本，仅支持未停用的本机脚本")

type hookQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func CheckHooks(ctx context.Context, q hookQuery, owner, node string, refs map[string]HookRef) error {
	for phase, ref := range refs {
		if !validHookPhase(phase) {
			return ErrInvalidHook
		}
		var exists bool
		err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM hooks h
   JOIN nodes n ON n.id=h.node_id AND n.owner_id=h.owner_id
   JOIN hook_versions v ON v.hook_id=h.id
   WHERE h.id=? AND v.rev=? AND h.owner_id=? AND h.node_id=? AND h.phase=? AND n.is_local=1 AND n.revoked_at IS NULL)`,
			ref.ID, ref.Rev, owner, node, phase).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			return ErrInvalidHook
		}
	}
	return nil
}

// The preview uses a read connection, while publication rechecks inside the write transaction.
func (c *CompiledFlow) CheckHooks(ctx context.Context, q hookQuery, owner string) error {
	for _, step := range c.Spec.Steps {
		if step.Op != "capture" {
			continue
		}
		var cfg CaptureConfig
		if err := json.Unmarshal(step.Config, &cfg); err != nil {
			return err
		}
		if err := CheckHooks(ctx, q, owner, step.RunnerID, cfg.Hooks); err != nil {
			return err
		}
	}
	return nil
}
