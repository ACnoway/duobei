import React, { useMemo, useState } from 'react';
import {
  Background,
  Connection,
  Controls,
  Edge,
  MarkerType,
  Node,
  NodeChange,
  Position,
  ReactFlow,
  applyNodeChanges,
} from '@xyflow/react';
import '@xyflow/react/dist/style.css';
import TaskHooks from './TaskHooks';
import ConfirmDialog from './ConfirmDialog';
import SourcePicker from './SourcePicker';
import FailedCopies, { cloudRootDenied, cloudWriteIssue, copyKey, CopyNotice, isCloud } from './FailedCopies';
import { apiFetch, FailedCopy, FlowItem, HookBindings, HookItem, NodeItem, RepoItem } from './api';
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
  obligation?: 'every' | 'selected' | 'extra';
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
  onSetup: () => void;
  onEdit: (draft: FlowItem | null) => void;
  onSaved: () => void;
  onTriggerRun: (flowId: string) => Promise<void>;
  onFlash: (type: 'ok' | 'danger' | 'warn', text: string) => void;
}

function copyTargetLabel(repos: RepoItem[], id?: string) {
  const repo = repos.find(r => r.id === id);
  return `${repo?.name || id || '未选仓库'}${isCloud(repo) ? '（网盘 · 会上传）' : ''}`;
}

function copyTargetBadge(repos: RepoItem[], id?: string) {
  const repo = repos.find(r => r.id === id);
  return repo ? `${repo.name}${isCloud(repo) ? '（网盘 · 会上传）' : ''}` : id || '未选仓库';
}

function defaultStep(idx: number, nodes: NodeItem[], repos: RepoItem[]): StepDraft {
  const runnerId = nodes.find(n => n.isLocal && !n.revokedAt)?.id || '';
  const writable = repos.find(r => r.canWrite && !isCloud(r))?.id || '';
  return {
    id: idx === 0 ? 'capture' : `step_${idx + 1}`,
    op: idx === 0 ? 'capture' : 'replicate',
    runnerId,
    sourceId: '',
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
    selectionWindow: idx === 0 ? 'previous_day' : '',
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

type FlowStep = FlowItem['steps'][number];

const immediateCopy = { select: 'all', obligation: 'every', selectionWindow: '', label: '全部版本' } as const;
const timedCopies = [
  { select: 'all', obligation: 'every', selectionWindow: 'since_previous', label: '时段内全部版本' },
  { select: 'latest_in_window', obligation: 'selected', selectionWindow: 'since_previous', label: '每个时段最后一份' },
  { select: 'last_per_day', obligation: 'selected', selectionWindow: 'closed_days', label: '每天最后一份（已结束的自然日）' },
] as const;

function isTimed(trigger: StepDraft['trigger']) {
  return trigger === 'interval' || trigger === 'calendar' || trigger === 'cron';
}

// Reading a prototype must not migrate it. Only on_success historically allowed implicit defaults.
function copyPolicy(schedule: FlowStep['schedule'], obligation?: string) {
  if (schedule.trigger === 'on_success' && !schedule.selectionWindow && (!schedule.select || schedule.select === 'all')
    && (!obligation || obligation === 'every')) return immediateCopy;
  if (isTimed(schedule.trigger)) return timedCopies.find(p => p.select === schedule.select
    && p.obligation === obligation && p.selectionWindow === schedule.selectionWindow);
}

function policyFields({ select, obligation, selectionWindow }: typeof immediateCopy | typeof timedCopies[number]) {
  return { select, obligation, selectionWindow };
}

function triggerChange(step: StepDraft, trigger: StepDraft['trigger']): Partial<StepDraft> {
  const patch: Partial<StepDraft> = { trigger };
  if (trigger === 'calendar') patch.seconds = Math.max(1, Math.floor(step.seconds / 86400)) * 86400;
  if (step.op !== 'replicate' || trigger === 'manual') return patch;

  if (trigger === 'on_success') return { ...patch, ...policyFields(immediateCopy) };
  // Only switch a known immediate preset to timed defaults. Keep custom windows intact.
  if (!isTimed(step.trigger) && copyPolicy({ ...step, trigger: 'on_success' }, step.obligation)) {
    return { ...patch, ...policyFields(timedCopies[0]) };
  }
  return patch;
}

function repositoryIssue(steps: Pick<FlowStep, 'op' | 'sourceId' | 'targetId'>[], repos: RepoItem[]) {
  const copies = steps.filter(s => s.op === 'replicate');
  const repo = (id?: string) => repos.find(r => r.id === id);
  if (copies.length && (steps.some(s => s.op === 'capture' && isCloud(repo(s.targetId)))
    || copies.some(s => isCloud(repo(s.sourceId))))) {
    return '网盘不能作为复制源。请先备份到本机硬盘仓库，再复制到网盘；如需直接备份到网盘，请移除复制步骤。';
  }
  if (copies.some(s => !repo(s.sourceId))) return '请选择本机硬盘仓库作为复制源。';
  for (const step of steps) {
    if (step.op !== 'capture' && step.op !== 'replicate') continue;
    const target = repo(step.targetId);
    const issue = cloudWriteIssue(target);
    if (target && issue) return `「${target.name}」${issue}，请恢复授权或更换目标。`;
    if (!target?.canWrite) return '请选择已登记的可写仓库（没有的话先去「存储仓库」添加）。';
  }
  return '';
}

function automaticIssue(flow: Pick<FlowItem, 'steps' | 'defaults'>, nodes: NodeItem[], repos: RepoItem[]) {
  const issue = repositoryIssue(flow.steps, repos);
  if (issue) return issue;
  const capture = flow.steps.find(s => s.op === 'capture');
  const copies = flow.steps.filter(s => s.op === 'replicate');
  if (!capture || flow.steps.length !== copies.length + 1 || capture.requires?.length || capture.sourceId
    || !isTimed(capture.schedule.trigger) || capture.config?.consistency === 'maintenance'
    || !nodes.some(n => n.id === capture.runnerId && n.isLocal && !n.revokedAt)) return '需有且仅有一个本机在线定时备份，其余步骤为直接复制。';
  if (!flow.defaults?.timezone?.trim() || (flow.defaults.missed && flow.defaults.missed !== 'merge')) return '请填写时区，并将错过定时的处理方式设为「合为一次补备份」。';
  const targets = new Set<string>();
  for (const step of flow.steps) {
    const repo = repos.find(r => r.id === step.targetId)!;
    const keys = [`id:${repo.id}`, repo.nativeId && `native:${repo.nativeId}`, repo.physicalKey && `physical:${repo.physicalKey}`];
    for (const key of keys) {
      if (!key) continue;
      if (targets.has(key)) return '备份和各复制分支的目标仓库不能重复。';
      targets.add(key);
    }
  }
  for (const c of copies) {
    if (c.runnerId !== capture.runnerId || c.sourceId !== capture.targetId || c.requires?.length !== 1 || c.requires[0] !== capture.id)
      return `步骤 ${c.id} 需在同一本机上直接且仅依赖备份步骤，从其目标仓库读取。`;
    const unsupported = Object.entries(c.config || {}).some(([k, value]) => value !== undefined && k !== 'mode' && k !== 'obligation');
    if (unsupported || (c.config?.mode && c.config.mode !== 'online')) return `步骤 ${c.id} 仅支持在线复制模式和必达设置。`;
    if (!copyPolicy(c.schedule, c.config?.obligation)) return `请为步骤 ${c.id} 选择支持的自动选版策略。`;
  }
  return '';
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

// App remounts FlowDualEditor when entering/leaving a draft. Keep only live POSTs across those mounts.
const activeCopies = new Set<string>();
const copyListeners = new Set<(flowId: string, finished: boolean) => void>();

export default function FlowDualEditor(props: Props) {
  const { draft, flows, repos, nodes, ready, running, blocked, onNew, onEdit, onSaved, onTriggerRun, onFlash } = props;
  const [pending, setPending] = useState('');
  const [failedFlowId, setFailedFlowId] = useState('');
  const failedFlow = flows.find(f => f.id === failedFlowId);
  const [sending, setSending] = useState(() => new Set(activeCopies));
  const [copyRefresh, refreshCopies] = React.useReducer(n => n + 1, 0);
  React.useLayoutEffect(() => {
    if (draft) return;
    const update = (flowId: string, finished: boolean) => {
      setSending(new Set(activeCopies));
      if (finished && failedFlowId === flowId) refreshCopies();
    };
    copyListeners.add(update);
    return () => { copyListeners.delete(update); };
  }, [draft, failedFlowId]);
  if (draft) return <Editor {...props} existing={draft === 'new' ? undefined : draft} />;

  const hasLocal = nodes.some(n => n.isLocal && !n.revokedAt);
  const hasTarget = repos.some(r => r.canWrite && !cloudRootDenied(r));
  const needsSetup = ready && !flows.length && (!hasLocal || !hasTarget);
  const retryCopy = async (flow: FlowItem, item: FailedCopy): Promise<CopyNotice | undefined> => {
    const key = copyKey(flow.id, item);
    if (blocked || activeCopies.has(key)) return;
    activeCopies.add(key);
    copyListeners.forEach(update => update(flow.id, false));
    const { flowRev, stepId, batchId, sourceRepoId, targetRepoId } = item;
    try {
      await apiFetch('/replications', {
        method: 'POST',
        body: { flowId: flow.id, flowRev, stepId, batchId, sourceRepoId, targetRepoId, mode: 'online', retryFailedOnly: true },
      });
      return { ok: true, text: `批次 ${batchId} 补传成功。` };
    } catch (err) {
      const status = (err as { status?: number }).status;
      const reason = status === 409 ? '仓库忙碌或批次状态已变化' : status === 423 ? '保险库已锁定' : '补传未确认成功';
      return { ok: false, text: `批次 ${batchId}：${reason}。请刷新列表核对状态，必要时再手动补传。` };
    } finally {
      activeCopies.delete(key);
      copyListeners.forEach(update => update(flow.id, true));
      onSaved();
    }
  };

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

  return <>
    <div className="page-title">
      <div>
        <h2>备份任务</h2>
        <p className="page-subtitle">定时备份到本机硬盘成功后，可立即复制到其他硬盘或 Rclone 网盘，也可由各分支定时选版。暂停会保留复制时点。「立即备份」产生的版本不参与自动复制。</p>
      </div>
      {!needsSetup && <button className="btn" disabled={!ready} onClick={onNew}>新建备份</button>}
    </div>
    <section className="card">
      {ready && !flows.length && (
        needsSetup ? <div className="empty-state">
          <p>{!hasLocal ? '先启用面板本机，才能选择要备份的目录。' : '还没有可写且已授权的仓库。先选择备份要存到哪里。'}</p>
          <button className="btn" onClick={props.onSetup}>{!hasLocal ? '前往概览启用本机' : '前往存储仓库'}</button>
        </div> : <div className="empty-state">还没有备份任务。新建一个后，可以先手动跑一次看看效果，再打开自动备份。</div>
      )}
      {flows.map(f => {
        const step = f.steps.find(s => s.op === 'capture');
        const copies = f.steps.filter(s => s.op === 'replicate');
        const manual = step?.schedule.trigger === 'manual';
        const target = repos.find(r => r.id === step?.targetId);
        const unavailable = automaticIssue(f, nodes, repos);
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
              {copies.map(c => {
                const issue = f.enabled && cloudWriteIssue(repos.find(r => r.id === c.targetId));
                return <div className="muted-line" key={c.id}>
                  复制到 {copyTargetLabel(repos, c.targetId)} · {scheduleLabel(c)}
                  {' · '}{copyPolicy(c.schedule, c.config?.obligation)?.label || '原型策略'}
                  {f.enabled && !!c.nextAt && <span title="按当前浏览器时区显示"> · 下次选版：{fmtTime(c.nextAt)}</span>}
                  {(isTimed(c.schedule.trigger) || !!c.waitingCopies) && <span className="badge">候选 {c.waitingCopies ?? 0} 批</span>}
                  {!!c.pendingCopies && <span className="badge warn">待传 {c.pendingCopies} 批</span>}
                  {!!c.failedCopies && <span className="badge warn">失败 {c.failedCopies} 批</span>}
                  {c.dispatchError && <span className="badge warn">{c.dispatchError}</span>}
                  {issue && <div className="banner warn">{issue}，恢复授权后仍启用的任务会上传积压批次。如不希望上传，请暂停定时。</div>}
                </div>;
              })}
              {f.enabled && !!step?.nextAt && (
                <div className="muted-line" title="按当前浏览器时区显示">下次备份：{fmtTime(step.nextAt)}</div>
              )}
              {f.enabled && step?.dispatchError && <div className="badge warn mt-8">{step.dispatchError}</div>}
              {!f.enabled && (!manual || copies.length > 0) && unavailable && (
                <div className="muted-line">当前配置不支持自动定时。{unavailable}</div>
              )}
            </div>
            <div className="row flow-row-actions">
              <button className="btn secondary" disabled={!!pending} onClick={() => onEdit(f)}>编辑</button>
              {(f.enabled || !unavailable) && (
                <button className="btn secondary" disabled={!!pending || (!f.enabled && blocked)} onClick={() => toggle(f)}>
                  {pending === f.id ? '更新中…' : f.enabled ? '暂停定时' : '开启定时'}
                </button>
              )}
              <button className="btn secondary" aria-haspopup="dialog" onClick={() => setFailedFlowId(f.id)}>失败复制</button>
              <button className="btn" disabled={blocked || !!running} onClick={() => onTriggerRun(f.id)}>
                {running === f.id ? '启动中…' : '立即备份'}
              </button>
            </div>
          </div>
        );
      })}
      {failedFlow && <FailedCopies key={failedFlow.id} flow={failedFlow} repos={repos} blocked={blocked}
        sending={sending} refreshKey={copyRefresh} onRetry={retryCopy} onFlash={onFlash} onClose={() => setFailedFlowId('')} />}
    </section>
  </>;
}

function Editor({ existing, initialRepoId, nodes, repos, hooks, onManageHooks, onSaved, onEdit, onFlash }: Props & { existing?: FlowItem }) {
  const [viewMode, setViewMode] = useState<'canvas' | 'form'>('form');
  const [layoutRev, setLayoutRev] = useState(0);
  const [working, setWorking] = useState('');
  const [flowName, setFlowName] = useState(existing?.name || '本机备份');
  const [timezone, setTimezone] = useState(existing?.defaults?.timezone || 'Asia/Shanghai');
  const [missed, setMissed] = useState(existing?.defaults?.missed || 'merge');
  const retries = existing ? existing.defaults?.retries ?? 0 : 3;
  const [copyRetries, setCopyRetries] = useState(existing?.defaults?.copyRetries ?? 0);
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
      obligation: st.config?.obligation,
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
  const [confirmExit, setConfirmExit] = useState(false);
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
    defaults: { timezone, missed, retries, copyRetries: hasCopies ? copyRetries : undefined },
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
          selectionWindow: st.trigger === 'on_success' && st.op !== 'replicate' ? undefined : st.selectionWindow || undefined,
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
    const source = repos.find(r => r.id === parent?.targetId);
    if (source && !isCloud(source)) ns.sourceId = source.id;
    ns.targetId = repos.find(r => r.canWrite && !isCloud(r) && !steps.some(s => s.targetId === r.id))?.id || '';
    ns.requires = parent ? [parent.id] : [];
    markChanged();
    setLayoutDirty(true);
    setSteps((prev) => [...prev, ns]);
    setPositions((prev) => ({ ...prev, [ns.id]: { x: 40 + steps.length * 340, y: 100 } }));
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
        sourcePosition: Position.Right,
        targetPosition: Position.Left,
        position: positions[st.id] || { x: 40 + idx * 340, y: 100 },
        data: {
          label: (
            <div className="flow-node-content">
              <strong className="flow-node-title">{stepOpLabel(st.op)}</strong>
              {st.op === 'replicate' && (
                <div className="flow-node-target">→ {copyTargetBadge(repos, st.targetId)}</div>
              )}
              <div className="flow-node-meta">{scheduleLabelFromValues(st.trigger, st.seconds, st.expr)}</div>
              {st.op === 'replicate' && (
                <div className="flow-node-meta">{copyPolicy(st, st.obligation)?.label || '原型策略'}</div>
              )}
            </div>
          ),
        },
        style: {
          background: selectedStepId === st.id ? '#1e3a8a' : '#19253f',
          color: '#eaf0fa',
          border: selectedStepId === st.id ? '2px solid #60a5fa' : '1px solid #394e7a',
          borderRadius: 10,
          padding: '10px 12px',
          fontSize: 13,
          lineHeight: 1.45,
          width: 256,
          textAlign: 'left',
          boxShadow: selectedStepId === st.id ? '0 0 0 3px rgba(59,130,246,0.22)' : '0 2px 8px rgba(0,0,0,0.28)',
        },
      })),
    [steps, positions, selectedStepId, repos]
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
          markerEnd: { type: MarkerType.ArrowClosed, color: '#60a5fa', width: 16, height: 16 },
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
                {repos.map(r => <option key={r.id} value={r.id} disabled={cloudRootDenied(r) || (st.op === 'replicate' && isCloud(r))}>
                  {r.name} · {storageLabel(r.locator)}{cloudRootDenied(r) && '（目录授权已移除）'}
                </option>)}
              </select>
            </label>
          )}
          {st.op !== 'verify' && (
            <label>保存到哪个仓库
              <select value={st.targetId} onChange={e => change({ targetId: e.target.value })}>
                <option value="">请选择可写仓库</option>
                {repos.map(r => <option key={r.id} value={r.id} disabled={!r.canWrite || cloudRootDenied(r)}>
                  {r.name} · {storageLabel(r.locator)}{!r.canWrite && '（只读）'}{cloudRootDenied(r) && '（目录授权已移除）'}
                </option>)}
              </select>
            </label>
          )}
        </div>
        {st.op === 'capture' && (
          <>
            <label>要备份的目录（每行一个）
              <textarea placeholder="比如 /srv/site" value={st.pathsText} onChange={e => change({ pathsText: e.target.value })} />
            </label>
            {runner?.isLocal && !runner.revokedAt && <SourcePicker paths={st.pathsText} initialRoots={runner.capabilities?.allowedSources ?? []} onChange={pathsText => change({ pathsText })} />}
            {runner && !runner.isLocal && <p className="hint">远端设备的备份源和目标由该设备授权。请在设备页使用「远端备份」。</p>}
            {isCloud(repos.find(r => r.id === st.targetId)) && <p className="hint">目标是网盘，运行时会将加密备份上传到所选仓库。请先用一个小目录试备份。</p>}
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
          <label>{st.op === 'replicate' ? '何时复制' : '多久备份一次'}
            <select value={st.trigger} onChange={e => change(triggerChange(st, e.target.value as StepDraft['trigger']))}>
              <option value="manual">仅手动</option>
              <option value="interval">固定间隔</option>
              <option value="calendar">每隔几天</option>
              <option value="cron">按时间表（Cron）</option>
              {(steps.length > 1 || st.trigger === 'on_success') && <option value="on_success">上一步完成后{st.op === 'replicate' && '（全部版本，每批必达）'}</option>}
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
        {st.op === 'replicate' && <CopyPolicyField step={st} change={change} />}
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

  const hasCopies = steps.some(st => st.op === 'replicate');
  const unavailable = hasCopies && automaticIssue(toFlowSpec(), nodes, repos);
  const missingNode = steps.some(st => !nodes.some(n => n.id === st.runnerId && !n.revokedAt));
  const cloudTargets = repos.filter(r => isCloud(r) && steps.some(st => st.op === 'replicate' && st.targetId === r.id));
  const repoIssue = repositoryIssue(steps, repos);
  const needsSource = steps.some(st => st.op === 'capture' && !st.pathsText.trim());
  const invalidInterval = steps.some(st => (st.trigger === 'interval' || st.trigger === 'calendar') &&
    (st.seconds <= 0 || !Number.isInteger(st.trigger === 'calendar' ? st.seconds / 86400 : st.seconds)));
  const hookConflict = steps.length > 1 && steps.some(st => Object.keys(st.bindings).length);
  const clearAllHooks = () => {
    markChanged();
    setSteps(prev => prev.map(s => Object.keys(s.bindings).length ? { ...s, bindings: {} } : s));
  };
  const issue = !flowName.trim() ? '请先填一个任务名称'
    : missingNode ? '请先在「设备」页启用本机，并选择执行设备'
    : repoIssue ? repoIssue
    : hookConflict ? '多步骤任务暂不支持脚本，请先移除脚本选择'
    : needsSource ? '请填写至少一个要备份的目录'
    : invalidInterval ? '间隔时间必须是正整数'
    : '';

  return (
    <>
      <div className="page-title">
        <div>
          <h2>{existing ? `编辑备份 · 第 ${existing.activeRev} 版` : '新建备份'}</h2>
          <p className="page-subtitle">表单与流程图共用同一份草稿，切换视图不会丢失修改或触发发布。</p>
        </div>
        <div className="row editor-toolbar">
          <div className="view-switch" role="group" aria-label="编辑视图">
            <button type="button" aria-pressed={viewMode === 'form'} disabled={!layoutReady} onClick={() => setViewMode('form')}>表单视图</button>
            <button type="button" aria-pressed={viewMode === 'canvas'} disabled={!layoutReady} onClick={() => setViewMode('canvas')}>流程图视图</button>
          </div>
          <button type="button" className="btn secondary" disabled={!!working} onClick={addStep}>加一步</button>
          <button type="button" className="btn secondary" disabled={!!working} onClick={() => {
            if (!dirty && !layoutDirty) onEdit(null);
            else setConfirmExit(true);
          }}>返回列表</button>
        </div>
      </div>
      <fieldset className="card editor" disabled={!!working} onChange={markChanged}>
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
                fitViewOptions={{ padding: 0.25 }}
              >
                <Background color="#243354" gap={20} />
                <Controls />
              </ReactFlow>
            </div>
            {selectedStep && stepFields(selectedStep)}
          </div>
        ) : (
          <div className="editor-steps">{steps.map(stepFields)}</div>
        )}
        <div className="inset-card task-defaults-card">
          <h3>任务级设置</h3>
          {cloudTargets.length > 0 && <p className="hint">
            目标网盘：{cloudTargets.map(r => `${r.name}（${r.locator}）`).join('、')}。复制时会上传备份数据。请先在网盘上准备并登记可写的独立仓库；目标不可用时不会自动初始化仓库。
          </p>}
          {hasCopies && <label>复制失败自动重试次数
            <select className="w-280" value={copyRetries} onChange={e => setCopyRetries(Number(e.target.value))}>
              <option value={0}>0 次（默认关闭）</option>
              {[1, 2, 3].map(count => <option key={count} value={count}>最多 {count} 次</option>)}
            </select>
            <span className="field-hint">所有复制分支共用。仅定时备份的自动复制遇到 Restic 临时锁冲突、超时等可识别的临时错误时重试，首次等待约 30 秒，之后每次翻倍。手动补传失败不自动重试。</span>
          </label>}
          <details>
            <summary>错过定时怎么办：{missedLabel(missed)}</summary>
            <select aria-label="错过定时的处理方式" className="w-280" value={missed} onChange={e => setMissed(e.target.value as typeof missed)}>
              <option value="merge">合为一次补备份（推荐）</option>
              <option value="replay">逐次补跑</option>
              <option value="skip">直接跳过</option>
            </select>
          </details>
          <p className="hint mb-0">发布后默认暂停，可在列表开启定时。本机在线备份请选择「合为一次补备份」。{(hasCopies || existing?.steps.some(st => st.op === 'replicate')) && '各复制分支共用任务时区，只复制定时备份。暂停保留复制时点，重新发布后旧版待传和未选版的批次只能手动补传。'}</p>
        </div>
        {hookConflict && (
          <div className="banner warn space-between mt-12 mb-0" role="alert">
            <span>多步骤任务暂不支持自定义脚本（当前有 {steps.filter(s => Object.keys(s.bindings).length).map(s => s.id).join('、')} 绑定了脚本）。</span>
            <button type="button" className="btn secondary sm" onClick={clearAllHooks}>移除脚本选择</button>
          </div>
        )}
        {unavailable && !issue && <p className="hint mt-12 mb-0">此计划暂不能开启定时：{unavailable} 可按原型预览和保存。</p>}
        <div className="editor-actions">
          <div className="row">
            <button className="btn" disabled={!!issue} onClick={handlePublish}>{working === 'publish' ? '发布中…' : '保存并发布'}</button>
            <button className="btn secondary" disabled={!!issue} onClick={handlePreview}>{working === 'preview' ? '计算中…' : '预览时间表'}</button>
            {existing && layoutDirty && layoutReady && <button className="btn secondary" onClick={handleSaveLayoutOnly}>仅保存位置</button>}
          </div>
          {issue && !hookConflict && <span className="editor-issue">{issue}</span>}
        </div>
        {previewResult && (
          <div className="inset-card">
            <div className="row">
              <strong>执行预览</strong>
              <span className="muted">顺序：<code>{previewResult.order.join(' → ')}</code></span>
              <span className="muted">校验码：<code>{previewResult.digest.slice(0, 16)}</code></span>
            </div>
            {steps.map(st => {
              const list = previewResult.schedulePreviews?.[st.id];
              const copy = st.op === 'replicate';
              const policy = copy && copyPolicy(st, st.obligation);
              if (!list?.length && !(copy && st.trigger === 'on_success')) return null;
              return <div key={st.id} className="mt-8 small">
                步骤 <code>{st.id}</code> {copy && `复制到 ${copyTargetLabel(repos, st.targetId)} · ${policy ? policy.label : '原型策略'} · `}
                {list?.length ? `接下来 ${list.length} 次${copy ? '选版' : '运行'}时间（浏览器时区）：` : '上一步完成后'}
                {!!list?.length && <ul className="preview-list">
                  {list.map((t, i) => (
                    <li key={i}>
                      {formatPreviewTime(t.fireAt)}
                      <span className="muted">（范围：{i === 0 && policy && policy.selectionWindow === 'since_previous' ? '首次启用时' : formatPreviewTime(t.windowStart)} ~ {formatPreviewTime(t.windowEnd)}）</span>
                    </li>
                  ))}
                </ul>}
              </div>;
            })}
          </div>
        )}
      </fieldset>
      {confirmExit && (
        <ConfirmDialog
          title="放弃未保存的修改"
          body={<p>还有没保存的修改，返回列表后本次改动将不会保留。确定返回吗？</p>}
          confirmLabel="放弃并返回"
          tone="danger"
          onConfirm={() => { setConfirmExit(false); onEdit(null); }}
          onCancel={() => setConfirmExit(false)}
        />
      )}
    </>
  );
}

function CopyPolicyField({ step, change }: { step: StepDraft; change: (patch: Partial<StepDraft>) => void }) {
  const policy = copyPolicy(step, step.obligation);
  const choices = step.trigger === 'on_success' ? [immediateCopy] : timedCopies;
  return <>
    {step.trigger !== 'manual' && <label>复制哪些版本
      <select value={policy?.select || ''} onChange={e => {
        const next = choices.find(p => p.select === e.target.value);
        if (next) change(policyFields(next));
      }}>
        {!policy && <option value="" disabled>保留原型策略（不自动执行）</option>}
        {choices.map(p => <option key={p.select} value={p.select}>{p.label}</option>)}
      </select>
      <span className="field-hint">
        {!policy ? `当前选版 / 窗口 / 必达：${step.select || '未设'} / ${step.selectionWindow || '未设'} / ${step.obligation || '未设'}。重新选择才会替换。`
          : policy === immediateCopy ? '定时备份成功后立即复制，每批必达。'
          : policy.selectionWindow === 'closed_days' ? '按任务时区划分自然日，当天结束后才选取最后一份。仅选中批次必达。'
          : `从上次选版时点到本次，首个时段从启用时开始。${policy.obligation === 'every' ? '每批必达。' : '仅选中批次必达。'}`}
      </span>
    </label>}
    {step.trigger !== 'on_success' && <details>
      <summary>原型计划设置（自定义组合可能无法开启定时）</summary>
      <label>原型选版
        <select value={step.select} onChange={e => change({ select: e.target.value })}>
          <option value="">未设置</option>
          {step.select && !timedCopies.some(p => p.select === step.select) && <option value={step.select}>{step.select}</option>}
          {timedCopies.map(p => <option key={p.select} value={p.select}>{p.label}</option>)}
        </select>
      </label>
      <label>选版窗口<input value={step.selectionWindow} onChange={e => change({ selectionWindow: e.target.value })} /></label>
      <label>是否必须成功
        <select value={step.obligation || ''} onChange={e => change({ obligation: e.target.value as StepDraft['obligation'] || undefined })}>
          <option value="">未设置</option>
          <option value="every">每批都必须成功</option>
          <option value="selected">只要求选中的批次</option>
          <option value="extra">额外备份（不拦后续清理）</option>
        </select>
      </label>
    </details>}
  </>;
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
