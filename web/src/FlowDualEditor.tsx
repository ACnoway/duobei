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
  draft: FlowItem | 'new' | null;
  initialRepoId: string;
  ready: boolean;
  blocked: boolean;
  running: string;
  onNew: () => void;
  onEdit: (draft: FlowItem | null) => void;
  onSaved: () => void;
  onTriggerRun: (flowId: string) => Promise<void>;
  onFlash: (type: 'ok' | 'danger' | 'warn', text: string) => void;
}

function defaultStep(idx: number, nodes: NodeItem[], repos: RepoItem[]): StepDraft {
  const runnerId = nodes.find(n => n.isLocal && !n.revokedAt)?.id || '';
  const writable = repos.find(r => r.canWrite)?.id || '';
  return {
    id: idx === 0 ? 'capture' : `step_${idx + 1}`,
    op: idx === 0 ? 'capture' : 'replicate',
    runnerId,
    sourceId: idx === 0 ? '' : writable,
    targetId: idx === 0 ? writable : '',
    requires: [],
    pathsText: '',
    excludesText: '',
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

function scheduleLabel(step: FlowItem['steps'][number]) {
  const { trigger, seconds, expr } = step.schedule;
  switch (trigger) {
    case 'manual': return '仅手动';
    case 'on_success': return '上游成功后';
    case 'cron': return `Cron · ${expr}`;
    case 'calendar': return `每 ${Math.max(1, Math.floor((seconds || 0) / 86400))} 天`;
    case 'interval': return seconds && seconds % 3600 === 0 ? `每 ${seconds / 3600} 小时` : `每 ${seconds} 秒`;
  }
}

export default function FlowDualEditor(props: Props) {
  const { draft, flows, repos, nodes, ready, running, blocked, onNew, onEdit, onSaved, onTriggerRun, onFlash } = props;
  const [pending, setPending] = useState('');
  if (draft) return <Editor {...props} existing={draft === 'new' ? undefined : draft} />;

  const toggle = async (f: FlowItem) => {
    setPending(f.id);
    try {
      await apiFetch(`/flows/${f.id}/state`, { method: 'PATCH', body: { enabled: !f.enabled }, ifMatch: `"v${f.activeRev}"` });
      onSaved();
      onFlash('ok', f.enabled ? '流程已暂停（运行中任务不受影响）' : '流程定时调度已启用');
    } catch (err: any) {
      onFlash('danger', err.message);
    } finally {
      setPending('');
    }
  };

  return (
    <section className="card">
      <div className="space-between">
        <h2>备份流程</h2>
        <button className="btn" disabled={!ready} onClick={onNew}>新建备份</button>
      </div>
      <p className="muted">定时运行仅支持本机单步在线采集。暂停调度不会取消正在运行的任务。</p>
      {ready && !flows.length && <p>还没有备份流程。新建后可先手动运行，再启用调度。</p>}
      {flows.map(f => {
        const step = f.steps[0];
        const manual = step?.schedule.trigger === 'manual';
        const target = repos.find(r => r.id === step?.targetId);
        const local = nodes.some(n => n.id === step?.runnerId && n.isLocal);
        const schedulable = local && f.steps.length === 1 && step.op === 'capture' && !manual && !!f.defaults?.timezone
          && step.schedule.trigger !== 'on_success' && step.config?.consistency !== 'maintenance'
          && (!f.defaults?.missed || f.defaults.missed === 'merge');
        return (
          <div key={f.id} className="list-entry space-between">
            <div>
              <div className="row">
                <strong>{f.name}</strong>
                <span className={`badge ${f.enabled ? 'ok' : ''}`}>{f.enabled ? '调度中' : manual ? '仅手动' : '已暂停'}</span>
              </div>
              <div className="muted">v{f.activeRev} · {f.steps.length > 1 ? `${f.steps.length} 个步骤` : target?.name || step?.targetId} {step && !manual && `· ${scheduleLabel(step)} · ${f.defaults?.timezone || '请核对时区'}`}</div>
              {f.enabled && !!step?.nextAt && <div>下次运行：{new Date(step.nextAt).toLocaleString()}（浏览器时间）</div>}
              {f.enabled && step?.dispatchError && <div className="badge warn">{step.dispatchError}</div>}
              {!f.enabled && !manual && !schedulable && <div className="muted">当前配置不支持定时，请编辑并重新发布。</div>}
            </div>
            <div className="row">
              <button className="btn secondary" disabled={!!pending} onClick={() => onEdit(f)}>编辑</button>
              {(f.enabled || schedulable) && (
                <button className="btn secondary" disabled={!!pending || (!f.enabled && blocked)} onClick={() => toggle(f)}>
                  {pending === f.id ? '更新中…' : f.enabled ? '暂停调度' : '启用调度'}
                </button>
              )}
              <button className="btn" disabled={blocked || !!running} onClick={() => onTriggerRun(f.id)}>{running === f.id ? '启动中…' : '立即运行'}</button>
            </div>
          </div>
        );
      })}
    </section>
  );
}

function Editor({ existing, initialRepoId, nodes, repos, onSaved, onEdit, onFlash }: Props & { existing?: FlowItem }) {
  const [viewMode, setViewMode] = useState<'canvas' | 'form'>('form');
  const [layoutRev, setLayoutRev] = useState(0);
  const [working, setWorking] = useState('');
  const [flowName, setFlowName] = useState(existing?.name || '本机备份');
  const [timezone, setTimezone] = useState(existing?.defaults?.timezone || 'Asia/Shanghai');
  const [missed, setMissed] = useState(existing?.defaults?.missed || 'merge');
  const retries = existing ? existing.defaults?.retries ?? 0 : 3;
  const [steps, setSteps] = useState<StepDraft[]>(() => {
    if (!existing) {
      const step = defaultStep(0, nodes, repos);
      if (initialRepoId) step.targetId = initialRepoId;
      return [step];
    }
    return existing.steps.map(st => ({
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
  });
  const [selectedStepId, setSelectedStepId] = useState(steps[0]?.id);
  const [positions, setPositions] = useState<Record<string, { x: number; y: number }>>({});
  const [layoutDirty, setLayoutDirty] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [layoutReady, setLayoutReady] = useState(!existing);
  React.useEffect(() => {
    if (!dirty && !layoutDirty) return;
    const warn = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = true;
    };
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [dirty, layoutDirty]);
  React.useEffect(() => {
    if (!existing) return;
    let active = true;
    apiFetch<{ layoutRev: number; layout: { positions?: typeof positions } }>(`/flows/${existing.id}/layout`)
      .then(data => {
        if (!active) return;
        setPositions(data.layout?.positions || {});
        setLayoutRev(data.layoutRev);
        setLayoutReady(true);
      })
      .catch(err => { if (active) onFlash('warn', `无法加载画布布局：${err.message}。仍可使用表单。`); });
    return () => { active = false; };
  }, [existing]);

  const [previewResult, setPreviewResult] = useState<{
    digest: string;
    order: string[];
    schedulePreviews?: Record<string, TriggerPreview[]>;
  } | null>(null);

  const markChanged = () => {
    setDirty(true);
    setPreviewResult(null);
  };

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
          : st.op === 'replicate' ? { obligation: st.obligation } : {};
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

  const addStep = () => {
    const ns = defaultStep(steps.length, nodes, repos);
    let index = steps.length + 1;
    while (steps.some(s => s.id === ns.id)) ns.id = `step_${++index}`;
    ns.sourceId = selectedStep?.targetId || ns.sourceId;
    ns.targetId = repos.find(r => r.canWrite && r.id !== ns.sourceId)?.id || '';
    ns.requires = selectedStep ? [selectedStep.id] : [];
    markChanged();
    setLayoutDirty(true);
    setSteps((prev) => [...prev, ns]);
    setPositions((prev) => ({ ...prev, [ns.id]: { x: 60 + steps.length * 240, y: 120 } }));
    setSelectedStepId(ns.id);
  };

  const updateStep = (id: string, patch: Partial<StepDraft>) => {
    markChanged();
    setSteps((prev) => prev.map((s) => (s.id === id ? { ...s, ...patch } : s)));
  };

  const toggleDependency = (stepId: string, reqId: string) => {
    if (stepId === reqId) return;
    markChanged();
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
    setWorking('preview');
    try {
      const res = await apiFetch('/flows/preview', { method: 'POST', body: toFlowSpec() });
      setPreviewResult(res);
    } catch (err: any) {
      onFlash('danger', err.message);
    } finally {
      setWorking('');
    }
  };

  const saveLayout = async (flowId: string) => {
    const res = await apiFetch(`/flows/${flowId}/layout`, {
      method: 'PUT', body: { layout: { positions } }, ifMatch: `"l${layoutRev}"`,
    });
    setLayoutRev(res.layoutRev);
    setLayoutDirty(false);
  };

  const handlePublish = async () => {
    setWorking('publish');
    try {
      const spec = toFlowSpec();
      await apiFetch('/flows/preview', { method: 'POST', body: spec });
      const res = existing
        ? await apiFetch(`/flows/${existing.id}`, { method: 'PUT', body: spec, ifMatch: `"v${existing.activeRev}"` })
        : await apiFetch('/flows', { method: 'POST', body: spec });
      let warning = '';
      if (layoutDirty && layoutReady) {
        try {
          await saveLayout(res.flow.id);
        } catch (err: any) {
          warning = `，但布局未保存：${err.message}`;
        }
      }
      onSaved();
      onEdit(null);
      onFlash(warning ? 'warn' : 'ok', `已发布「${flowName}」v${res.rev}，调度未启用${warning}`);
    } catch (err: any) {
      onFlash('danger', err.status === 412 ? '流程已有新版本，请保留修改内容，返回列表重新打开。' : err.message);
    } finally {
      setWorking('');
    }
  };

  const handleSaveLayoutOnly = async () => {
    if (!existing) return;
    setWorking('layout');
    try {
      await saveLayout(existing.id);
      onFlash('ok', '布局已保存，备份计划不变');
    } catch (err: any) {
      onFlash('danger', err.message);
    } finally {
      setWorking('');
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
    if (!changes.some(c => c.type === 'position') || working) return;
    setLayoutDirty(true);
    const updated = applyNodeChanges(changes, rfNodes);
    const nextPos: Record<string, { x: number; y: number }> = { ...positions };
    for (const n of updated) {
      nextPos[n.id] = n.position;
    }
    setPositions(nextPos);
  };

  const onConnect = (conn: Connection) => {
    if (working) return;
    if (conn.source && conn.target && conn.source !== conn.target) {
      markChanged();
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

  const stepFields = (st: StepDraft) => {
    const runner = nodes.find(n => n.id === st.runnerId);
    const change = (patch: Partial<StepDraft>) => updateStep(st.id, patch);
    return (
      <section key={st.id} className="step-fields">
        {(steps.length > 1 || viewMode === 'canvas') && (
          <div className="space-between">
            <strong>步骤 · {st.id}</strong>
            {steps.length > 1 && (
              <button className="btn secondary" onClick={() => {
                const rest = steps.filter(s => s.id !== st.id);
                if (rest.some(s => s.requires.includes(st.id))) {
                  onFlash('warn', '请先取消其他步骤对此步骤的依赖');
                  return;
                }
                markChanged();
                setSteps(rest);
                setSelectedStepId(rest[0].id);
                setPositions(prev => { const next = { ...prev }; delete next[st.id]; return next; });
                setLayoutDirty(true);
              }}>移除步骤</button>
            )}
          </div>
        )}
        {(steps.length > 1 || viewMode === 'canvas' || st.op !== 'capture') && (
          <label>步骤动作
            <select value={st.op} onChange={e => change({ op: e.target.value as StepDraft['op'] })}>
              <option value="capture">采集备份</option>
              <option value="replicate">分支复制</option>
              <option value="verify">校验</option>
              {st.op === 'evict' && <option value="evict">清理</option>}
            </select>
          </label>
        )}
        <div className="grid-2">
          <label>执行节点
            <select value={st.runnerId} onChange={e => change({ runnerId: e.target.value })}>
              <option value="">选择节点</option>
              {nodes.map(n => <option key={n.id} value={n.id} disabled={!!n.revokedAt}>{n.name}{n.isLocal ? '' : '（远端）'}</option>)}
            </select>
          </label>
          {st.op !== 'capture' && (
            <label>源仓库
              <select value={st.sourceId} onChange={e => change({ sourceId: e.target.value })}>
                <option value="">选择源仓库</option>
                {repos.map(r => <option key={r.id} value={r.id}>{r.name}</option>)}
              </select>
            </label>
          )}
          {st.op !== 'verify' && (
            <label>目标仓库
              <select value={st.targetId} onChange={e => change({ targetId: e.target.value })}>
                <option value="">选择可写仓库</option>
                {repos.map(r => <option key={r.id} value={r.id} disabled={!r.canWrite}>{r.name}{!r.canWrite && '（只读）'}</option>)}
              </select>
            </label>
          )}
        </div>
        {st.op === 'capture' && (
          <>
            <label>源目录（每行一个）
              <textarea placeholder="例如 /srv/site" value={st.pathsText} onChange={e => change({ pathsText: e.target.value })} />
              {!!runner?.capabilities?.allowedSources?.length && <span>允许范围：{runner.capabilities.allowedSources.join('、')}</span>}
            </label>
            <details>
              <summary>排除规则与 SQLite {st.excludesText || st.sqliteText ? '· 已配置' : ''}</summary>
              <label>排除规则（每行一个）<textarea placeholder="例如 *.tmp" value={st.excludesText} onChange={e => change({ excludesText: e.target.value })} /></label>
              <label>SQLite 数据库（每行一个）<textarea value={st.sqliteText} onChange={e => change({ sqliteText: e.target.value })} /></label>
            </details>
          </>
        )}
        <div className="grid-2">
          <label>备份频率
            <select value={st.trigger} onChange={e => {
              const trigger = e.target.value as StepDraft['trigger'];
              change({ trigger, seconds: trigger === 'calendar' ? Math.max(1, Math.floor(st.seconds / 86400)) * 86400 : st.seconds });
            }}>
              <option value="manual">仅手动</option>
              <option value="interval">固定间隔</option>
              <option value="calendar">每隔几天</option>
              <option value="cron">Cron 表达式</option>
              {(steps.length > 1 || st.trigger === 'on_success') && <option value="on_success">上游成功后</option>}
            </select>
          </label>
          {st.trigger === 'cron' && <label>五字段 Cron<input value={st.expr} onChange={e => change({ expr: e.target.value })} /></label>}
          {st.trigger === 'calendar' && <label>间隔天数<input type="number" min={1} value={st.seconds / 86400 || ''} onChange={e => change({ seconds: Number(e.target.value) * 86400 })} /></label>}
          {st.trigger === 'interval' && <IntervalField seconds={st.seconds} onChange={seconds => change({ seconds })} />}
        </div>
        {st.op === 'replicate' && (
          <div className="grid-2">
            <div>
              <label>选版策略</label>
              <select value={st.select} onChange={(e) => updateStep(st.id, { select: e.target.value })}>
                <option value="all">all（全部待传）</option>
                <option value="last_per_day">last_per_day（每天最后一份）</option>
                <option value="latest_in_window">latest_in_window（窗口最新一份）</option>
              </select>
            </div>
            <div>
              <label>交付要求</label>
              <select value={st.obligation} onChange={(e) => updateStep(st.id, { obligation: e.target.value as any })}>
                <option value="every">every（每批必达）</option>
                <option value="selected">selected（仅选中批次必达）</option>
                <option value="extra">extra（额外副本）</option>
              </select>
            </div>
          </div>
        )}
        {steps.length > 1 && (
          <div className="row">
            <span className="muted">前置步骤</span>
            {steps.filter((x) => x.id !== st.id).map((other) => (
              <button
                key={other.id}
                type="button"
                className={`btn ${st.requires.includes(other.id) ? '' : 'secondary'}`}
                style={{ padding: '4px 8px', fontSize: 12 }}
                onClick={() => toggleDependency(st.id, other.id)}
              >
                {st.requires.includes(other.id) ? '✓ ' : '+ '}{other.id}
              </button>
            ))}
          </div>
        )}
      </section>
    );
  };

  const missingNode = steps.some(st => !nodes.some(n => n.id === st.runnerId && !n.revokedAt));
  const missingTarget = steps.some(st => ['capture', 'replicate'].includes(st.op) && !repos.some(r => r.id === st.targetId && r.canWrite));
  const needsSource = steps.some(st => st.op === 'capture' && !st.pathsText.trim());
  const invalidInterval = steps.some(st => (st.trigger === 'interval' || st.trigger === 'calendar') &&
    (st.seconds <= 0 || !Number.isInteger(st.trigger === 'calendar' ? st.seconds / 86400 : st.seconds)));
  const issue = !flowName.trim() ? '请填写流程名称' : missingNode ? '请在节点页启用本机节点并选择执行节点'
    : missingTarget ? '请选择可写的目标仓库，可在存储仓库页新建' : needsSource ? '请填写源目录'
    : invalidInterval ? '间隔必须是正整数秒或整天' : '';
  return (
    <fieldset className="card editor" disabled={!!working} onChange={markChanged}>
      <div className="space-between">
        <h2>{existing ? `编辑备份 · v${existing.activeRev}` : '新建备份'}</h2>
        <div className="row">
          <button className="btn secondary" onClick={() => {
            if ((!dirty && !layoutDirty) || window.confirm('放弃未保存的修改并返回列表？')) onEdit(null);
          }}>返回列表</button>
          <button className="btn secondary" disabled={!layoutReady} onClick={() => setViewMode(viewMode === 'canvas' ? 'form' : 'canvas')}>
            {viewMode === 'canvas' ? '切换表单' : '切换画布'}
          </button>
          <button className="btn secondary" onClick={addStep}>添加步骤</button>
        </div>
      </div>
      <div className="grid-2">
        <label>流程名称<input value={flowName} onChange={e => setFlowName(e.target.value)} /></label>
        <label>时区<input value={timezone} onChange={e => setTimezone(e.target.value)} placeholder="Asia/Shanghai" /></label>
      </div>
      {viewMode === 'canvas' ? (
        <div className="canvas-grid">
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
          {selectedStep && stepFields(selectedStep)}
        </div>
      ) : steps.map(stepFields)}
      <details>
        <summary>错过计划时：{missed === 'merge' ? '合并为一次' : missed === 'skip' ? '跳过' : '逐次补跑'}</summary>
        <select aria-label="补跑策略" value={missed} onChange={e => setMissed(e.target.value as typeof missed)}>
          <option value="merge">合并为一次</option>
          <option value="replay">逐次补跑</option>
          <option value="skip">跳过</option>
        </select>
      </details>
      <p className="muted">发布时自动校验，发布后调度暂停。仅本机单步在线采集支持定时，补跑需选「合并为一次」。</p>
      <div className="row">
        <button className="btn" disabled={!!issue} onClick={handlePublish}>{working === 'publish' ? '正在发布…' : '发布流程'}</button>
        <button className="btn secondary" disabled={!!issue} onClick={handlePreview}>{working === 'preview' ? '校验中…' : '预览计划'}</button>
        {existing && layoutDirty && layoutReady && <button className="btn secondary" onClick={handleSaveLayoutOnly}>仅保存布局</button>}
        {issue && <span className="muted">{issue}</span>}
      </div>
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
    </fieldset>
  );
}

function IntervalField({ seconds, onChange }: { seconds: number; onChange: (value: number) => void }) {
  const [unit, setUnit] = useState(seconds % 3600 === 0 ? 3600 : seconds % 60 === 0 ? 60 : 1);
  return (
    <div>
      <label>间隔时长</label>
      <div className="interval">
        <input aria-label="间隔时长" type="number" min={1} value={seconds / unit || ''} onChange={e => onChange(Number(e.target.value) * unit)} />
        <select aria-label="间隔单位" value={unit} onChange={e => {
          const next = Number(e.target.value);
          onChange(seconds / unit * next);
          setUnit(next);
        }}>
          <option value={3600}>小时</option>
          <option value={60}>分钟</option>
          <option value={1}>秒</option>
        </select>
      </div>
    </div>
  );
}
