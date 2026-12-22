import { HookBindings, HookItem, HookPhase, NodeItem } from './api';
import { hookPhaseLabel } from './ui';

const phases: HookPhase[] = ['pre', 'post_success', 'finally'];

export default function TaskHooks({ runner, hooks, bindings, onChange, onManage, single }: {
  runner?: NodeItem;
  hooks: HookItem[];
  bindings: HookBindings;
  onChange: (next: HookBindings) => void;
  onManage: () => void;
  single: boolean;
}) {
  const count = Object.keys(bindings).length;
  const supported = single && runner?.isLocal && !runner.revokedAt;
  return (
    <details className="task-hooks">
      <summary>自定义脚本{count ? ` · 已选 ${count} 个` : '（可选）'}</summary>
      <div className="space-between mb-12">
        <span className="muted">任务固定使用所选版本。备份前失败会停止采集，失败或取消后仍尝试收尾。</span>
        <button type="button" className="btn secondary sm" onClick={onManage}>管理脚本</button>
      </div>
      {!supported ? <p className="hint">仅支持本机、单步、在线备份。</p> : !runner.capabilities?.scriptsEnabled && (
        <p className="banner warn">本机未启用脚本。可以先保存选择，执行或开启定时前需在本机启用 DUOBEI_ENABLE_SCRIPTS 并刷新本机。</p>
      )}
      {(supported || !!count) && <div className="grid-3">
        {phases.map(phase => {
          const selected = bindings[phase];
          const options = hooks.filter(h => h.nodeId === runner?.id && h.phase === phase);
          const current = options.find(h => h.id === selected?.id);
          const pinned = selected && (!supported || current?.activeRev !== selected.rev);
          return <label key={phase}>{hookPhaseLabel(phase)}
            <select value={pinned ? 'pinned' : selected?.id ?? ''} onChange={e => {
              const next = { ...bindings };
              const hook = options.find(h => h.id === e.target.value);
              if (hook) next[phase] = { id: hook.id, rev: hook.activeRev };
              else delete next[phase];
              onChange(next);
            }}>
              <option value="">不执行</option>
              {pinned && <option value="pinned" disabled>{current?.name ?? selected.id} · v{selected.rev}（已固定）</option>}
              {supported && options.map(h => <option key={h.id} value={h.id}>{h.name} · v{h.activeRev}</option>)}
            </select>
            {supported && !options.length && <span className="field-hint">此设备暂无该阶段脚本</span>}
          </label>;
        })}
      </div>}
    </details>
  );
}
