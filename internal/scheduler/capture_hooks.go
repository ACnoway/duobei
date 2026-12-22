package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/hooks"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

var errCaptureScriptsDisabled = errors.New("本机未启用自定义脚本，请在设备本地启用或从备份任务移除脚本")

// Resolve the exact version against this attempt, not the currently active task or
// script revision. Do not keep a DB connection or vault lock while the script runs.
func (r *Runner) runCaptureHook(ctx context.Context, attemptID, phase string, ref flow.HookRef, log func(string, string)) bool {
	spec := hooks.ScriptSpec{HookID: ref.ID, HookRev: ref.Rev, Phase: phase}
	var node string
	err := r.vault.WithEnvelopeTx(ctx, func(tx *vault.EnvelopeTx) error {
		var key int
		var wrapped, sealed []byte
		var args string
		err := tx.QueryRowContext(ctx, `SELECT n.id,v.interpreter,v.args_json,v.workdir,v.timeout_seconds,v.run_as,v.key_version,v.wrapped_key,v.sealed_body
   FROM attempts a JOIN step_runs sr ON sr.id=a.step_run_id JOIN flows f ON f.id=sr.flow_id
   JOIN nodes n ON n.id=a.node_id AND n.owner_id=f.owner_id AND n.is_local=1 AND n.revoked_at IS NULL
   JOIN hooks h ON h.node_id=n.id AND h.owner_id=f.owner_id JOIN hook_versions v ON v.hook_id=h.id
   WHERE a.id=? AND a.state='running' AND h.id=? AND h.phase=? AND v.rev=?`, attemptID, ref.ID, phase, ref.Rev).Scan(
			&node, &spec.Interpreter, &args, &spec.WorkDir, &spec.TimeoutSeconds, &spec.RunAs, &key, &wrapped, &sealed)
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(args), &spec.Args); err != nil {
			return err
		}
		body, err := tx.Open(vault.HookTag(ref.ID, ref.Rev), key, wrapped, sealed)
		if err != nil {
			return err
		}
		spec.Body = string(body)
		return nil
	})
	label := fmt.Sprintf("脚本 %s · %s v%d", phase, ref.ID, ref.Rev)
	if err != nil {
		log("error", label+"：无法读取指定版本或权限已变更")
		return false
	}
	result := hooks.RunScript(ctx, r.agentCfg.EnableScripts, r.agentCfg.WorkDir, spec)
	// Never propagate stdout/stderr to a task log: arbitrary output may contain secrets.
	_, err = r.db.SQL.ExecContext(context.Background(), `INSERT INTO hook_runs(id,attempt_id,hook_id,hook_rev,node_id,phase,state,exit_code,duration_ms,created_at)
  VALUES(?,?,?,?,?,?,?,?,?,?)`, store.NewID("hrn"), attemptID, ref.ID, ref.Rev, node, phase, result.State, result.ExitCode, result.DurationMs, store.NowMillis())
	if err != nil {
		log("error", label+"：执行记录写入失败，请核查后再试")
		return false
	}
	if result.State != "succeeded" {
		log("error", fmt.Sprintf("%s：%s，退出码 %d", label, result.State, result.ExitCode))
		return false
	}
	log("info", fmt.Sprintf("%s：成功，耗时 %d ms", label, result.DurationMs))
	return true
}
