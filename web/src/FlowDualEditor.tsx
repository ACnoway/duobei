import React, { useMemo, useState } from 'react';
import {
  Background,
  Connection,
  Controls,
  Edge,
  Node,
  NodeChange,
  ReactFlow,
  applyNodeChanges,
} from '@xyflow/react';
import '@xyflow/react/dist/style.css';
import { apiFetch, FlowItem, NodeItem, RepoItem } from './api';

export interface StepDraft {
  id: string;
  op: 'capture' | 'replicate' | 'verify' | 'evict';
  runnerId: string;
  sourceId: string;
  targetId: string;
  requires: string[];
  pathsText: string;
  excludesText: string;
  sqliteText: string;
  consistency: 'online' | 'maintenance';
  obligation: 'every' | 'selected' | 'extra';
  trigger: 'manual' | 'on_success' | 'interval' | 'calendar' | 'cron';
  seconds: number;
  expr: string;
  anchor?: string;
  originalConfig?: FlowItem['steps'][number]['config'];
  selectionWindow: string;
  select: string;
}

interface TriggerPreview {
  fireAt: string;
  windowStart: string;
  windowEnd: string;
}

interface Props {
  nodes: NodeItem[];
  repos: RepoItem[];
  flows: FlowItem[];
  onSaved: () => Promise<void>;
  onTriggerRun: (flowId: string) => Promise<void>;
  onFlash: (type: 'ok' | 'danger' | 'warn', text: string) => void;
}

function defaultStep(idx: number, nodes: NodeItem[], repos: RepoItem[]): StepDraft {
  const runnerId = nodes[0]?.id || '';
  const writable = repos.find((r) => r.canWrite)?.id || repos[0]?.id || '';
  return {
    id: idx === 0 ? 'capture' : `step_${idx + 1}`,
    op: idx === 0 ? 'capture' : 'replicate',
    runnerId,
    sourceId: idx === 0 ? '' : writable,
    targetId: writable,
    requires: [],
    pathsText: '/srv/site',
    excludesText: '*.tmp',
    sqliteText: '',
    consistency: 'online',
    obligation: 'every',
    trigger: idx === 0 ? 'interval' : 'cron',
    seconds: 21600,
    expr: '0 1 * * *',
    selectionWindow: 'previous_day',
    select: 'all',
  };
}

export default function FlowDualEditor({ nodes, repos, flows, onSaved, onTriggerRun, onFlash }: Props) {
  const [viewMode, setViewMode] = useState<'canvas' | 'form'>('canvas');
  const [editingFlowId, setEditingFlowId] = useState<string>('');
  const [editingRev, setEditingRev] = useState<number>(0);
  const [layoutRev, setLayoutRev] = useState<number>(0);

  // Unified normalized draft shared across Canvas and Form views
  const [flowName, setFlowName] = useState('网站与多目标备份');
  const [timezone, setTimezone] = useState('Asia/Shanghai');
  const [retries, setRetries] = useState(3);
  const [missed, setMissed] = useState<'merge' | 'replay' | 'skip'>('merge');
  const [steps, setSteps] = useState<StepDraft[]>(() => [defaultStep(0, nodes, repos)]);
  const [selectedStepId, setSelectedStepId] = useState<string>('capture');

  // Independent visual layout (dragging cards NEVER modifies steps or execution rev)
  const [positions, setPositions] = useState<Record<string, { x: number; y: number }>>({
    capture: { x: 40, y: 80 },
  });

  const [previewResult, setPreviewResult] = useState<{
    digest: string;
    order: string[];
    schedulePreviews?: Record<string, TriggerPreview[]>;
  } | null>(null);

  const toFlowSpec = () => ({
    schema: 1,
    name: flowName,
    defaults: { timezone, missed, retries },
    steps: steps.map((st) => {
      const cfg: Record<string, any> =
        st.op === 'capture'
          ? {
              paths: st.pathsText.split('\n').map((x) => x.trim()).filter(Boolean),
              excludes: st.excludesText.split('\n').map((x) => x.trim()).filter(Boolean),
              sqlite: st.sqliteText.split('\n').map((x) => x.trim()).filter(Boolean),
              consistency: st.consistency,
            }
          : { obligation: st.obligation };
      return {
        id: st.id,
        op: st.op,
        runnerId: st.runnerId,
        sourceId: st.sourceId || undefined,
        targetId: st.targetId || undefined,
        requires: st.requires,
        config: { ...st.originalConfig, ...cfg },
        schedule: {
          trigger: st.trigger,
          anchor: st.anchor,
          seconds: st.trigger === 'interval' || st.trigger === 'calendar' ? st.seconds : undefined,
          expr: st.trigger === 'cron' ? st.expr : undefined,
          selectionWindow: st.selectionWindow || undefined,
          select: st.select || undefined,
        },
      };
    }),
  });

  const loadExistingFlow = async (f: FlowItem) => {
    setEditingFlowId(f.id);
    setEditingRev(f.activeRev);
    setFlowName(f.name);
    setTimezone(f.defaults?.timezone || 'Asia/Shanghai');
    setMissed(f.defaults?.missed || 'merge');
    setRetries(f.defaults?.retries ?? 0);
    setPreviewResult(null);
    const loadedSteps: StepDraft[] = f.steps.map((st) => ({
      id: st.id,
      op: st.op,
      runnerId: st.runnerId,
      sourceId: st.sourceId || '',
      targetId: st.targetId || '',
      requires: st.requires || [],
      pathsText: (st.config?.paths || []).join('\n'),
      excludesText: (st.config?.excludes || []).join('\n'),
      sqliteText: (st.config?.sqlite || []).join('\n'),
      consistency: st.config?.consistency || 'online',
      obligation: st.config?.obligation || 'every',
      originalConfig: st.config,
      trigger: st.schedule.trigger,
      seconds: st.schedule.seconds ?? (st.schedule.trigger === 'calendar' ? 86400 : 21600),
      expr: st.schedule.expr ?? '0 1 * * *',
      anchor: st.schedule.anchor,
      selectionWindow: st.schedule.selectionWindow ?? '',
      select: st.schedule.select ?? '',
    }));
    setSteps(loadedSteps);
    if (loadedSteps.length > 0) setSelectedStepId(loadedSteps[0].id);

    try {
      const lres = await apiFetch<{ layoutRev: number; layout: { positions?: Record<string, { x: number; y: number }> } }>(
        `/flows/${f.id}/layout`
      );
      setLayoutRev(lres.layoutRev || 0);
      if (lres.layout?.positions && Object.keys(lres.layout.positions).length > 0) {
        setPositions(lres.layout.positions);
      } else {
        const autoPos: Record<string, { x: number; y: number }> = {};
        loadedSteps.forEach((s, idx) => {
          autoPos[s.id] = { x: 40 + idx * 250, y: 80 + (idx % 2) * 90 };
        });
        setPositions(autoPos);
      }
    } catch {
      // ignore layout fetch failure
    }
    onFlash('ok', `已加载流程「${f.name}」(rev ${f.activeRev})，画布与表单共享同一草稿`);
  };

  const addStep = () => {
    const ns = defaultStep(steps.length, nodes, repos);
    setSteps((prev) => [...prev, ns]);
    setPositions((prev) => ({ ...prev, [ns.id]: { x: 60 + steps.length * 240, y: 120 } }));
    setSelectedStepId(ns.id);
  };

  const updateStep = (id: string, patch: Partial<StepDraft>) => {
    setSteps((prev) => prev.map((s) => (s.id === id ? { ...s, ...patch } : s)));
  };

  const toggleDependency = (stepId: string, reqId: string) => {
    if (stepId === reqId) return;
    setSteps((prev) =>
      prev.map((s) => {
        if (s.id !== stepId) return s;
        const exists = s.requires.includes(reqId);
        return {
          ...s,
          requires: exists ? s.requires.filter((x) => x !== reqId) : [...s.requires, reqId],
        };
      })
    );
  };

  const handlePreview = async () => {
    try {
      const res = await apiFetch('/flows/preview', { method: 'POST', body: toFlowSpec() });
      setPreviewResult(res);
      onFlash('ok', `校验通过：拓扑序 [${res.order.join(' → ')}]，摘要 ${res.digest.slice(0, 12)}`);
    } catch (err: any) {
      onFlash('danger', err.message);
    }
  };

  const handlePublish = async () => {
    try {
      const spec = toFlowSpec();
      await apiFetch('/flows/preview', { method: 'POST', body: spec });
      let flowId = editingFlowId;
      if (editingFlowId) {
        const res = await apiFetch(`/flows/${editingFlowId}`, { method: 'PUT', body: spec, ifMatch: `"v${editingRev}"` });
        setEditingRev(res.rev);
      } else {
        const res = await apiFetch('/flows', { method: 'POST', body: spec });
        flowId = res.flow.id;
        setEditingFlowId(flowId);
        setEditingRev(res.rev);
      }
      if (flowId) {
        const lres = await apiFetch(`/flows/${flowId}/layout`, {
          method: 'PUT',
          body: { layout: { positions } },
        });
        setLayoutRev(lres.layoutRev);
      }
      await onSaved();
      onFlash('ok', `流程已发布（执行版本 rev ${editingFlowId ? editingRev + 1 : 1}），请核对后启用调度`);
    } catch (err: any) {
      onFlash('danger', err.message);
    }
  };

  const handleSaveLayoutOnly = async () => {
    if (!editingFlowId) {
      onFlash('warn', '请先发布流程，再单独保存画布布局');
      return;
    }
    try {
      const lres = await apiFetch(`/flows/${editingFlowId}/layout`, {
        method: 'PUT',
        body: { layout: { positions } },
      });
      setLayoutRev(lres.layoutRev);
      onFlash('ok', `画布布局已独立保存 (layoutRev l${lres.layoutRev})，未变更执行版本 rev ${editingRev}`);
    } catch (err: any) {
      onFlash('danger', err.message);
    }
  };

  const rfNodes: Node[] = useMemo(
    () =>
      steps.map((st, idx) => ({
        id: st.id,
        position: positions[st.id] || { x: 40 + idx * 240, y: 80 },
        data: {
          label: `${st.id} (${st.op})\n${st.trigger === 'cron' ? st.expr : st.trigger}`,
        },
        style: {
          background: selectedStepId === st.id ? '#1e3a8a' : '#18233f',
          color: '#e6edf7',
          border: selectedStepId === st.id ? '2px solid #60a5fa' : '1px solid #334155',
          borderRadius: 8,
          padding: 10,
          fontSize: 12,
          whiteSpace: 'pre-line',
          width: 185,
        },
      })),
    [steps, positions, selectedStepId]
  );

  const rfEdges: Edge[] = useMemo(() => {
    const list: Edge[] = [];
    for (const st of steps) {
      for (const req of st.requires) {
        list.push({
          id: `${req}->${st.id}`,
          source: req,
          target: st.id,
          animated: true,
          style: { stroke: '#60a5fa' },
        });
      }
    }
    return list;
  }, [steps]);

  const onNodesChange = (changes: NodeChange[]) => {
    const updated = applyNodeChanges(changes, rfNodes);
    const nextPos: Record<string, { x: number; y: number }> = { ...positions };
    for (const n of updated) {
      nextPos[n.id] = n.position;
    }
    setPositions(nextPos);
  };

  const onConnect = (conn: Connection) => {
    if (conn.source && conn.target && conn.source !== conn.target) {
      setSteps((prev) =>
        prev.map((s) =>
          s.id === conn.target && !s.requires.includes(conn.source!)
            ? { ...s, requires: [...s.requires, conn.source!] }
            : s
        )
      );
    }
  };

  const selectedStep = steps.find((s) => s.id === selectedStepId) || steps[0];

  return (
    <>
      <div className="card">
        <div className="space-between" style={{ marginBottom: 12 }}>
          <div>
            <h2 style={{ margin: 0 }}>流程双视图编辑器（画布 ↔ 表单共用同一草稿）</h2>
            <div style={{ fontSize: 12, color: 'var(--muted)' }}>
              切换视图保留未保存修改与布局；拖动节点仅更新独立 layoutRev，不生成新执行版本。
            </div>
          </div>
          <div className="row">
            <button className={`btn ${viewMode === 'canvas' ? '' : 'secondary'}`} onClick={() => setViewMode('canvas')}>
              画布视图 (React Flow)
            </button>
            <button className={`btn ${viewMode === 'form' ? '' : 'secondary'}`} onClick={() => setViewMode('form')}>
              步骤表单视图
            </button>
            <button className="btn secondary" onClick={addStep}>+ 添加步骤</button>
            <button className="btn secondary" onClick={handlePreview}>预览计划与未来 5 次触发</button>
            {editingFlowId && (
              <button className="btn secondary" onClick={handleSaveLayoutOnly}>仅保存布局 (l{layoutRev})</button>
            )}
            <button className="btn" onClick={handlePublish}>发布流程</button>
          </div>
        </div>

        <div className="grid-4" style={{ marginBottom: 12 }}>
          <div>
            <label>流程名称</label>
            <input value={flowName} onChange={(e) => setFlowName(e.target.value)} />
          </div>
          <div>
            <label>默认时区 (IANA)</label>
            <input value={timezone} onChange={(e) => setTimezone(e.target.value)} placeholder="Asia/Shanghai" />
          </div>
          <div>
            <label>错过窗口补跑策略</label>
            <select value={missed} onChange={(e) => setMissed(e.target.value as any)}>
              <option value="merge">merge（合并触发次数，保留逐窗选版）</option>
              <option value="replay">replay（逐窗口补跑）</option>
              <option value="skip">skip（跳过旧窗口并留记录）</option>
            </select>
          </div>
          <div>
            <label>当前编辑状态</label>
            <div style={{ paddingTop: 8, fontSize: 12 }}>
              {editingFlowId ? (
                <span><code>{editingFlowId}</code> · rev {editingRev} · layout l{layoutRev}</span>
              ) : (
                <span className="badge">新建草稿</span>
              )}
            </div>
          </div>
        </div>

        {viewMode === 'canvas' ? (
          <div className="grid-2" style={{ gridTemplateColumns: '1.6fr 1fr' }}>
            <div style={{ height: 420, border: '1px solid var(--border)', borderRadius: 8, background: '#070b17' }}>
              <ReactFlow
                nodes={rfNodes}
                edges={rfEdges}
                onNodesChange={onNodesChange}
                onConnect={onConnect}
                onNodeClick={(_, n) => setSelectedStepId(n.id)}
                fitView
              >
                <Background color="#263455" gap={18} />
                <Controls />
              </ReactFlow>
            </div>

            {selectedStep && (
              <div className="card" style={{ background: 'var(--surface-2)', marginBottom: 0 }}>
                <h3 style={{ marginBottom: 8 }}>步骤属性侧栏：<code>{selectedStep.id}</code></h3>
                <label>步骤动作 (op)</label>
                <select value={selectedStep.op} onChange={(e) => updateStep(selectedStep.id, { op: e.target.value as any })}>
                  <option value="capture">capture（采集备份）</option>
                  <option value="replicate">replicate（分支复制）</option>
                  <option value="verify">verify（校验）</option>
                </select>
                <label>执行节点</label>
                <select value={selectedStep.runnerId} onChange={(e) => updateStep(selectedStep.id, { runnerId: e.target.value })}>
                  <option value="">-- 选择节点 --</option>
                  {nodes.map((n) => <option key={n.id} value={n.id}>{n.name}</option>)}
                </select>
                {selectedStep.op !== 'capture' && (
                  <>
                    <label>源仓库</label>
                    <select value={selectedStep.sourceId} onChange={(e) => updateStep(selectedStep.id, { sourceId: e.target.value })}>
                      <option value="">-- 选择源仓库 --</option>
                      {repos.map((r) => <option key={r.id} value={r.id}>{r.name}</option>)}
                    </select>
                  </>
                )}
                {selectedStep.op !== 'verify' && (
                  <>
                    <label>目标仓库</label>
                    <select value={selectedStep.targetId} onChange={(e) => updateStep(selectedStep.id, { targetId: e.target.value })}>
                      <option value="">-- 选择目标仓库 --</option>
                      {repos.map((r) => <option key={r.id} value={r.id}>{r.name} ({r.canWrite ? '可写' : '只读'})</option>)}
                    </select>
                  </>
                )}
                {selectedStep.op === 'capture' && (
                  <>
                    <label>源目录（每行一个）</label>
                    <textarea value={selectedStep.pathsText} onChange={(e) => updateStep(selectedStep.id, { pathsText: e.target.value })} />
                    <label>SQLite 数据库（每行一个，在线一致导出）</label>
                    <textarea value={selectedStep.sqliteText} onChange={(e) => updateStep(selectedStep.id, { sqliteText: e.target.value })} />
                  </>
                )}
                <label>触发周期</label>
                <select value={selectedStep.trigger} onChange={(e) => updateStep(selectedStep.id, { trigger: e.target.value as any })}>
                  <option value="manual">manual（仅手动）</option>
                  <option value="on_success">on_success（跟随上游成功）</option>
                  <option value="interval">interval（固定间隔秒数）</option>
                  <option value="calendar">calendar（跨月每 N 天）</option>
                  <option value="cron">cron（五字段表达式）</option>
                </select>
                {selectedStep.trigger === 'cron' && (
                  <>
                    <label>Cron 表达式</label>
                    <input value={selectedStep.expr} onChange={(e) => updateStep(selectedStep.id, { expr: e.target.value })} />
                  </>
                )}
                {(selectedStep.trigger === 'interval' || selectedStep.trigger === 'calendar') && (
                  <>
                    <label>间隔秒数（每 6 小时=21600，每 3 天=259200）</label>
                    <input type="number" value={selectedStep.seconds} onChange={(e) => updateStep(selectedStep.id, { seconds: Number(e.target.value) })} />
                  </>
                )}
                {selectedStep.op === 'replicate' && (
                  <div className="grid-2">
                    <div>
                      <label>选版策略</label>
                      <select value={selectedStep.select} onChange={(e) => updateStep(selectedStep.id, { select: e.target.value })}>
                        <option value="all">all（全部待传）</option>
                        <option value="last_per_day">last_per_day（每天最后一份）</option>
                        <option value="latest_in_window">latest_in_window（窗口最新一份）</option>
                      </select>
                    </div>
                    <div>
                      <label>交付要求</label>
                      <select value={selectedStep.obligation} onChange={(e) => updateStep(selectedStep.id, { obligation: e.target.value as any })}>
                        <option value="every">every（每批必达）</option>
                        <option value="selected">selected（仅选中批次必达）</option>
                        <option value="extra">extra（额外副本）</option>
                      </select>
                    </div>
                  </div>
                )}
                <label>前置依赖 (requires)</label>
                <div className="row">
                  {steps.filter((x) => x.id !== selectedStep.id).map((other) => (
                    <button
                      key={other.id}
                      type="button"
                      className={`btn ${selectedStep.requires.includes(other.id) ? '' : 'secondary'}`}
                      style={{ padding: '4px 8px', fontSize: 12 }}
                      onClick={() => toggleDependency(selectedStep.id, other.id)}
                    >
                      {selectedStep.requires.includes(other.id) ? '✓ ' : '+ '}{other.id}
                    </button>
                  ))}
                </div>
              </div>
            )}
          </div>
        ) : (
          <div>
            {steps.map((st) => (
              <div key={st.id} className="card" style={{ background: 'var(--surface-2)' }}>
                <div className="space-between">
                  <strong>步骤 <code>{st.id}</code> ({st.op})</strong>
                  <span style={{ fontSize: 12, color: 'var(--muted)' }}>
                    依赖: {st.requires.length ? st.requires.join(', ') : '无'}
                  </span>
                </div>
                <div className="grid-4" style={{ marginTop: 8 }}>
                  <div>
                    <label>执行节点</label>
                    <select value={st.runnerId} onChange={(e) => updateStep(st.id, { runnerId: e.target.value })}>
                      <option value="">-- 选择 --</option>
                      {nodes.map((n) => <option key={n.id} value={n.id}>{n.name}</option>)}
                    </select>
                  </div>
                  <div>
                    <label>目标仓库</label>
                    <select value={st.targetId} onChange={(e) => updateStep(st.id, { targetId: e.target.value })}>
                      <option value="">-- 选择 --</option>
                      {repos.map((r) => <option key={r.id} value={r.id}>{r.name}</option>)}
                    </select>
                  </div>
                  <div>
                    <label>触发类型</label>
                    <select value={st.trigger} onChange={(e) => updateStep(st.id, { trigger: e.target.value as any })}>
                      <option value="manual">manual</option>
                      <option value="on_success">on_success</option>
                      <option value="interval">interval</option>
                      <option value="calendar">calendar</option>
                      <option value="cron">cron</option>
                    </select>
                  </div>
                  <div>
                    <label>选版策略</label>
                    <select value={st.select} onChange={(e) => updateStep(st.id, { select: e.target.value })}>
                      <option value="all">all</option>
                      <option value="last_per_day">last_per_day</option>
                      <option value="latest_in_window">latest_in_window</option>
                    </select>
                  </div>
                </div>
              </div>
            ))}
          </div>
        )}

        {previewResult && (
          <div className="card" style={{ background: 'var(--surface-2)', marginTop: 14, marginBottom: 0 }}>
            <strong>服务端预览结果</strong> · 拓扑序：<code>{previewResult.order.join(' → ')}</code> · 摘要：<code>{previewResult.digest.slice(0, 16)}</code>
            {previewResult.schedulePreviews && Object.entries(previewResult.schedulePreviews).map(([sid, list]) => (
              <div key={sid} style={{ marginTop: 8, fontSize: 12 }}>
                步骤 <code>{sid}</code> 未来 5 次触发：
                <ul style={{ margin: '4px 0 0 18px' }}>
                  {list.map((t, i) => (
                    <li key={i}>{t.fireAt}（选版窗口: {t.windowStart} ~ {t.windowEnd}）</li>
                  ))}
                </ul>
              </div>
            ))}
          </div>
        )}
      </div>

      <div className="card">
        <h3>已发布流程列表</h3>
        <p>定时运行支持本机单步在线采集，错过多次时合并采集一次。发布新版本会暂停调度，仅保存布局不影响计划。</p>
        {flows.length === 0 ? (
          <p style={{ color: 'var(--muted)' }}>尚无已发布流程。</p>
        ) : (
          <table>
            <thead>
              <tr><th>名称 / ID</th><th>版本 / 状态</th><th>步骤数</th><th>操作</th></tr>
            </thead>
            <tbody>
              {flows.map((f) => (
                <tr key={f.id}>
                  <td><strong>{f.name}</strong> <div><code>{f.id}</code></div></td>
                  <td>
                    <span className="badge">rev {f.activeRev}</span>{' '}
                    <span className={`badge ${f.enabled ? 'ok' : 'warn'}`}>{f.enabled ? '调度启用' : '已暂停'}</span>
                    {f.enabled && f.steps[0]?.nextAt && <div>计划时间：{new Date(f.steps[0].nextAt).toLocaleString()}（浏览器时区）</div>}
                    {f.enabled && f.steps[0]?.dispatchError && <div className="badge warn">{f.steps[0].dispatchError}</div>}
                  </td>
                  <td>{f.steps.length}</td>
                  <td>
                    <div className="row">
                      <button className="btn secondary" onClick={() => loadExistingFlow(f)}>在编辑器打开</button>
                      <button
                        className="btn secondary"
                        onClick={async () => {
                          try {
                            await apiFetch(`/flows/${f.id}/state`, { method: 'PATCH', body: { enabled: !f.enabled }, ifMatch: `"v${f.activeRev}"` });
                            await onSaved();
                            onFlash('ok', f.enabled ? '流程已暂停（运行中任务不受影响）' : '流程定时调度已启用');
                          } catch (err: any) {
                            onFlash('danger', err.message);
                          }
                        }}
                      >
                        {f.enabled ? '暂停调度' : '启用调度'}
                      </button>
                      <button className="btn" onClick={() => onTriggerRun(f.id)}>手动运行</button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </div>
    </>
  );
}
