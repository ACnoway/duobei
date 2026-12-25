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
import TaskHooks from './TaskHooks';
import { apiFetch, FlowItem, HookBindings, HookItem, NodeItem, RepoItem } from './api';
import { fmtTime, stepOpLabel, storageLabel } from './ui';

export interface StepDraft {
  id: string;
  op: 'capture' | 'replicate' | 'verify' | 'evict';
  runnerId: string;
  sourceId: string;
  targetId: string;
  requires: string[];
  bindings: HookBindings;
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
  hooks: HookItem[];
  onManageHooks: () => void;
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
    bindings: {},
    pathsText: '',
    excludesText: '',
    sqliteText: '',
    consistency: 'online',
    obligation: 'every',
    trigger: idx === 0 ? 'interval' : 'on_success',
    seconds: 21600,
    expr: '0 1 * * *',
    selectionWindow: 'previous_day',
    select: 'all',
  };
}

function scheduleLabelFromValues(trigger: StepDraft['trigger'], seconds?: number, expr?: string) {
  switch (trigger) {
    case 'manual': return '仅手动';
    case 'on_success': return '上一步完成后';
    case 'cron': return `定时 · ${expr}`;
    case 'calendar': return `每 ${Math.max(1, Math.floor((seconds || 0) / 86400))} 天`;
    case 'interval':
      if (seconds && seconds % 3600 === 0) return `每 ${seconds / 3600} 小时`;
      if (seconds && seconds % 60 === 0) return `每 ${seconds / 60} 分钟`;
      return `每 ${seconds} 秒`;
  }
}

function scheduleLabel(step: FlowItem['steps'][number]) {
  return scheduleLabelFromValues(step.schedule.trigger, step.schedule.seconds, step.schedule.expr);
}

function missedLabel(missed: string) {
  if (missed === 'merge') return '合为一次补备份';
  if (missed === 'skip') return '直接跳过';
  return '逐次补跑';
}

function formatPreviewTime(value: string) {
  const parsed = Date.parse(value);
  return Number.isNaN(parsed) ? value : fmtTime(parsed);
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
      onFlash('ok', f.enabled ? '已暂停自动备份（正在运行的任务会继续完成）' : '已开启自动备份');
    } catch (err: any) {
      onFlash('danger', err.message);
    } finally {
      setPending('');
    }
  };

  return (
    <section className="card">
      <div className="space-between section-head">
        <div>
          <h2>备份任务</h2>
          <p className="page-subtitle">本机在线备份可开启定时，成功后可自动复制到其他硬盘仓库。「立即备份」仅采集，不触发复制。</p>
        </div>
        <button className="btn" disabled={!ready} onClick={onNew}>新建备份</button>
      </div>
      {ready && !flows.length && (
        <div className="empty-state">还没有备份任务。新建一个后，可以先手动跑一次看看效果，再打开自动备份。</div>
      )}
      {flows.map(f => {
        const step = f.steps.find(s => s.op === 'capture');
        const copies = f.steps.filter(s => s.op === 'replicate');
        const manual = step?.schedule.trigger === 'manual';
        const target = repos.find(r => r.id === step?.targetId);
        const local = nodes.some(n => n.id === step?.runnerId && n.isLocal);
        const schedulable = step && local && !manual && !!f.defaults?.timezone
          && f.steps.length === copies.length + 1 && copies.every(c => c.runnerId === step.runnerId
            && c.sourceId === step.targetId && c.requires?.length === 1 && c.requires[0] === step.id
            && c.schedule.trigger === 'on_success' && (!c.schedule.select || c.schedule.select === 'all')
            && (!c.config?.obligation || c.config.obligation === 'every'))
          && step.schedule.trigger !== 'on_success' && step.config?.consistency !== 'maintenance'
          && (!f.defaults?.missed || f.defaults.missed === 'merge');
        return (
          <div key={f.id} className="list-entry space-between">
            <div>
              <div className="row">
                <strong>{f.name}</strong>
                <span className={`badge ${f.enabled ? 'ok' : ''}`}>{f.enabled ? '自动备份中' : manual ? '仅手动' : '已暂停'}</span>
              </div>
              <div className="muted-line">
                第 {f.activeRev} 版 · {f.steps.length > 1 ? `共 ${f.steps.length} 步` : `目标：${target?.name || step?.targetId}`}
                {step && !manual && ` · ${scheduleLabel(step)} · ${f.defaults?.timezone || '未设置时区'}`}
              </div>
              {step?.config?.hooks && <div className="muted-line">已绑定 {Object.keys(step.config.hooks).length} 个自定义脚本</div>}
              {copies.map(c => <div className="muted-line" key={c.id}>
                复制到 {repos.find(r => r.id === c.targetId)?.name || c.targetId} · {scheduleLabel(c)}
                {!!c.pendingCopies && <span className="badge warn">待传 {c.pendingCopies} 批</span>}
                {!!c.failedCopies && <span className="badge warn">失败 {c.failedCopies} 批，请查看运行记录</span>}
              </div>)}
              {f.enabled && !!step?.nextAt && (
                <div className="muted-line" title="按当前浏览器时区显示">下次备份：{fmtTime(step.nextAt)}</div>
              )}
              {f.enabled && step?.dispatchError && <div className="badge warn mt-8">{step.dispatchError}</div>}
              {!f.enabled && !manual && !schedulable && (
                <div className="muted-line">当前配置不支持自动定时，请点「编辑」核对后重新发布。</div>
              )}
            </div>
            <div className="row">
              <button className="btn secondary" disabled={!!pending} onClick={() => onEdit(f)}>编辑</button>
              {(f.enabled || schedulable) && (
                <button className="btn secondary" disabled={!!pending || (!f.enabled && blocked)} onClick={() => toggle(f)}>
                  {pending === f.id ? '更新中…' : f.enabled ? '暂停定时' : '开启定时'}
                </button>
              )}
              <button className="btn" disabled={blocked || !!running} onClick={() => onTriggerRun(f.id)}>
                {running === f.id ? '启动中…' : '立即备份'}
              </button>
            </div>
          </div>
        );
      })}
    </section>
  );
}

function Editor({ existing, initialRepoId, nodes, repos, hooks, onManageHooks, onSaved, onEdit, onFlash }: Props & { existing?: FlowItem }) {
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
      bindings: st.config?.hooks || {},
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
      .catch(err => { if (active) onFlash('warn', `流程图布局没能加载（${err.message}），可以先用表单继续编辑。`); });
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
        config: { ...st.originalConfig, ...cfg, hooks: st.op === 'capture' && Object.keys(st.bindings).length ? st.bindings : undefined },
        schedule: {
          trigger: st.trigger,
          anchor: st.anchor,
          seconds: st.trigger === 'interval' || st.trigger === 'calendar' ? st.seconds : undefined,
          expr: st.trigger === 'cron' ? st.expr : undefined,
          selectionWindow: st.trigger === 'on_success' ? undefined : st.selectionWindow || undefined,
          select: st.select || undefined,
        },
      };
    }),
  });

  const selectedStep = steps.find((s) => s.id === selectedStepId) || steps[0];

  const addStep = () => {
    const ns = defaultStep(steps.length, nodes, repos);
    let index = steps.length + 1;
    while (steps.some(s => s.id === ns.id)) ns.id = `step_${++index}`;
    const parent = steps.find(s => s.op === 'capture') || selectedStep;
    ns.runnerId = parent?.runnerId || ns.runnerId;
    ns.sourceId = parent?.targetId || ns.sourceId;
    ns.targetId = repos.find(r => r.canWrite && !r.locator?.startsWith('rclone:') && !steps.some(s => s.targetId === r.id))?.id || '';
    ns.requires = parent ? [parent.id] : [];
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
          warning = `，但流程图位置没保存成功：${err.message}`;
        }
      }
      onSaved();
      onEdit(null);
      onFlash(warning ? 'warn' : 'ok', `已发布「${flowName}」第 ${res.rev} 版（自动备份暂未打开，可先手动运行一次）${warning}`);
    } catch (err: any) {
      onFlash('danger', err.status === 412 ? '这个任务已被更新过，请先记住你的修改，返回列表重新打开。' : err.message);
    } finally {
      setWorking('');
    }
  };

  const handleSaveLayoutOnly = async () => {
    if (!existing) return;
    setWorking('layout');
    try {
      await saveLayout(existing.id);
      onFlash('ok', '流程图位置已保存，不影响备份计划');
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
          label: `${stepOpLabel(st.op)}\n${scheduleLabelFromValues(st.trigger, st.seconds, st.expr)}`,
        },
        style: {
          background: selectedStepId === st.id ? '#1e3a8a' : '#19253f',
          color: '#eaf0fa',
          border: selectedStepId === st.id ? '2px solid #60a5fa' : '1px solid #394e7a',
          borderRadius: 10,
          padding: '11px 12px',
          fontSize: 13,
          lineHeight: 1.5,
          whiteSpace: 'pre-line',
          width: 190,
          boxShadow: selectedStepId === st.id ? '0 0 0 3px rgba(59,130,246,0.22)' : '0 2px 8px rgba(0,0,0,0.28)',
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
          style: { stroke: '#60a5fa', strokeWidth: 2 },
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

  const stepFields = (st: StepDraft) => {
    const runner = nodes.find(n => n.id === st.runnerId);
    const change = (patch: Partial<StepDraft>) => updateStep(st.id, patch);
    return (
      <section key={st.id} className="step-fields">
        {(steps.length > 1 || viewMode === 'canvas') && (
          <div className="space-between">
            <strong>{stepOpLabel(st.op)} <span className="mono-id">({st.id})</span></strong>
            {steps.length > 1 && (
              <button className="btn secondary sm" onClick={() => {
                const rest = steps.filter(s => s.id !== st.id);
                if (rest.some(s => s.requires.includes(st.id))) {
                  onFlash('warn', '还有其他步骤依赖这一步，请先取消连线或前置勾选');
                  return;
                }
                markChanged();
                setSteps(rest);
                setSelectedStepId(rest[0].id);
                setPositions(prev => { const next = { ...prev }; delete next[st.id]; return next; });
                setLayoutDirty(true);
              }}>移除</button>
            )}
          </div>
        )}
        {(steps.length > 1 || viewMode === 'canvas' || st.op !== 'capture') && (
          <label>这一步做什么
            <select value={st.op} onChange={e => change({ op: e.target.value as StepDraft['op'], bindings: {} })}>
              <option value="capture">备份目录</option>
              <option value="replicate">复制到其他仓库</option>
              <option value="verify">校验副本</option>
              {st.op === 'evict' && <option value="evict">清理旧副本</option>}
            </select>
          </label>
        )}
        <div className="grid-2">
          <label>在哪个设备上执行
            <select value={st.runnerId} onChange={e => change({ runnerId: e.target.value, bindings: {} })}>
              <option value="">请选择设备</option>
              {nodes.map(n => <option key={n.id} value={n.id} disabled={!!n.revokedAt}>{n.name}{n.isLocal ? '（本机）' : '（远程）'}</option>)}
            </select>
          </label>
          {st.op !== 'capture' && (
            <label>从哪个仓库读取
              <select value={st.sourceId} onChange={e => change({ sourceId: e.target.value })}>
                <option value="">请选择仓库</option>
                {repos.map(r => <option key={r.id} value={r.id} disabled={st.op === 'replicate' && r.locator?.startsWith('rclone:')}>{r.name} · {storageLabel(r.locator)}</option>)}
              </select>
            </label>
          )}
          {st.op !== 'verify' && (
            <label>保存到哪个仓库
              <select value={st.targetId} onChange={e => change({ targetId: e.target.value })}>
                <option value="">请选择可写仓库</option>
                {repos.map(r => <option key={r.id} value={r.id} disabled={!r.canWrite || (st.op === 'replicate' && r.locator?.startsWith('rclone:'))}>{r.name} · {storageLabel(r.locator)}{!r.canWrite && '（只读）'}</option>)}
              </select>
            </label>
          )}
        </div>
        {st.op === 'capture' && (
          <>
            <label>要备份的目录（每行一个）
              <textarea placeholder="比如 /srv/site" value={st.pathsText} onChange={e => change({ pathsText: e.target.value })} />
              {!!runner?.capabilities?.allowedSources?.length && (
                <span className="field-hint">可填写范围：{runner.capabilities.allowedSources.join('、')}</span>
              )}
            </label>
            <TaskHooks runner={runner} hooks={hooks} bindings={st.bindings} onManage={onManageHooks}
              single={steps.length === 1 && st.consistency === 'online'} onChange={bindings => change({ bindings })} />
            <details>
              <summary>跳过规则与 SQLite 数据库{st.excludesText || st.sqliteText ? '（已填写）' : ''}</summary>
              <label>要跳过的文件或目录（每行一个）
                <textarea placeholder="比如 *.tmp" value={st.excludesText} onChange={e => change({ excludesText: e.target.value })} />
              </label>
              <label>SQLite 数据库文件（每行一个）
                <textarea placeholder="比如 /srv/site/app.db" value={st.sqliteText} onChange={e => change({ sqliteText: e.target.value })} />
              </label>
            </details>
          </>
        )}
        <div className="grid-2">
          <label>多久备份一次
            <select value={st.trigger} onChange={e => {
              const trigger = e.target.value as StepDraft['trigger'];
              change({ trigger, seconds: trigger === 'calendar' ? Math.max(1, Math.floor(st.seconds / 86400)) * 86400 : st.seconds });
            }}>
              <option value="manual">仅手动</option>
              <option value="interval">固定间隔</option>
              <option value="calendar">每隔几天</option>
              <option value="cron">按时间表（Cron）</option>
              {(steps.length > 1 || st.trigger === 'on_success') && <option value="on_success">上一步完成后</option>}
            </select>
          </label>
          {st.trigger === 'cron' && (
            <label>Cron 时间表
              <input value={st.expr} onChange={e => change({ expr: e.target.value })} placeholder="0 1 * * *" />
              <span className="field-hint">例如 0 1 * * * 表示每天凌晨 1 点</span>
            </label>
          )}
          {st.trigger === 'calendar' && (
            <label>每隔几天
              <input type="number" min={1} value={st.seconds / 86400 || ''} onChange={e => change({ seconds: Number(e.target.value) * 86400 })} />
            </label>
          )}
          {st.trigger === 'interval' && <IntervalField seconds={st.seconds} onChange={seconds => change({ seconds })} />}
        </div>
        {st.op === 'replicate' && (
          <div className="grid-2">
            <div>
              <label>复制哪些版本</label>
              <select value={st.select} onChange={(e) => updateStep(st.id, { select: e.target.value })}>
                <option value="all">全部未复制的版本</option>
                <option value="last_per_day">每天最后一份</option>
                <option value="latest_in_window">这个时段最新一份</option>
              </select>
            </div>
            <div>
              <label>是否必须成功</label>
              <select value={st.obligation} onChange={(e) => updateStep(st.id, { obligation: e.target.value as any })}>
                <option value="every">每批都必须成功</option>
                <option value="selected">只要求选中的批次</option>
                <option value="extra">额外备份（不拦后续清理）</option>
              </select>
            </div>
          </div>
        )}
        {steps.length > 1 && (
          <div className="row mt-8">
            <span className="muted">先等这些步骤完成：</span>
            {steps.filter((x) => x.id !== st.id).map((other) => (
              <button
                key={other.id}
                type="button"
                className={`btn sm ${st.requires.includes(other.id) ? '' : 'secondary'}`}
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
  const issue = !flowName.trim() ? '请先填一个任务名称'
    : missingNode ? '请先在「设备」页启用本机，并选择执行设备'
    : missingTarget ? '请选择一个可写仓库（没有的话先去「存储仓库」添加）'
    : steps.some(st => st.op === 'replicate' && repos.some(r => (r.id === st.sourceId || r.id === st.targetId) && r.locator?.startsWith('rclone:')))
      ? '网盘暂不支持跨仓复制，请在备份目录步骤中直接选择网盘作为目标'
    : steps.length > 1 && steps.some(st => Object.keys(st.bindings).length) ? '多步骤任务暂不支持脚本，请先移除脚本选择'
    : needsSource ? '请填写至少一个要备份的目录'
    : invalidInterval ? '间隔时间必须是正整数'
    : '';

  return (
    <fieldset className="card editor" disabled={!!working} onChange={markChanged}>
      <div className="space-between">
        <h2>{existing ? `编辑备份 · 第 ${existing.activeRev} 版` : '新建备份'}</h2>
        <div className="row">
          <button className="btn secondary" onClick={() => {
            if ((!dirty && !layoutDirty) || window.confirm('还有没保存的修改，确定返回列表吗？')) onEdit(null);
          }}>返回列表</button>
          <button className="btn secondary" disabled={!layoutReady} onClick={() => setViewMode(viewMode === 'canvas' ? 'form' : 'canvas')}>
            {viewMode === 'canvas' ? '表单视图' : '流程图视图'}
          </button>
          <button className="btn secondary" onClick={addStep}>加一步</button>
        </div>
      </div>
      <div className="grid-2">
        <label>任务名称<input value={flowName} onChange={e => setFlowName(e.target.value)} /></label>
        <label>时区<input value={timezone} onChange={e => setTimezone(e.target.value)} placeholder="Asia/Shanghai" /></label>
      </div>
      {viewMode === 'canvas' ? (
        <div className="canvas-grid">
          <div className="canvas-wrap">
            <ReactFlow
              nodes={rfNodes}
              edges={rfEdges}
              onNodesChange={onNodesChange}
              onConnect={onConnect}
              onNodeClick={(_, n) => setSelectedStepId(n.id)}
              fitView
            >
              <Background color="#243354" gap={20} />
              <Controls />
            </ReactFlow>
          </div>
          {selectedStep && stepFields(selectedStep)}
        </div>
      ) : steps.map(stepFields)}
      <details>
        <summary>错过定时怎么办：{missedLabel(missed)}</summary>
        <select aria-label="错过定时的处理方式" className="w-280" value={missed} onChange={e => setMissed(e.target.value as typeof missed)}>
          <option value="merge">合为一次补备份（推荐）</option>
          <option value="replay">逐次补跑</option>
          <option value="skip">直接跳过</option>
        </select>
      </details>
      <p className="hint">点「保存并发布」时会自动检查配置，发布后自动备份默认是暂停状态。本机在线备份请选择「合为一次补备份」。自动复制仅支持直接依赖采集的硬盘仓库，选「上一步完成后」、全部版本和每批必达。重新发布后旧版待传批次需手动补传。</p>
      <div className="row">
        <button className="btn" disabled={!!issue} onClick={handlePublish}>{working === 'publish' ? '发布中…' : '保存并发布'}</button>
        <button className="btn secondary" disabled={!!issue} onClick={handlePreview}>{working === 'preview' ? '计算中…' : '预览时间表'}</button>
        {existing && layoutDirty && layoutReady && <button className="btn secondary" onClick={handleSaveLayoutOnly}>仅保存位置</button>}
        {issue && <span className="muted">{issue}</span>}
      </div>
      {previewResult && (
        <div className="inset-card">
          <div className="row">
            <strong>执行预览</strong>
            <span className="muted">顺序：<code>{previewResult.order.join(' → ')}</code></span>
            <span className="muted">校验码：<code>{previewResult.digest.slice(0, 16)}</code></span>
          </div>
          {previewResult.schedulePreviews && Object.entries(previewResult.schedulePreviews).map(([sid, list]) => (
            <div key={sid} className="mt-8 small">
              步骤 <code>{sid}</code> 接下来 5 次运行时间：
              <ul className="preview-list">
                {list.map((t, i) => (
                  <li key={i}>
                    {formatPreviewTime(t.fireAt)}
                    <span className="muted">（范围：{formatPreviewTime(t.windowStart)} ~ {formatPreviewTime(t.windowEnd)}）</span>
                  </li>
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
      <label>间隔多久</label>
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
