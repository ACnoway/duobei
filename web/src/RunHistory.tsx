import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { apiFetch, RunDetail, RunItem, RunReplay } from './api';
import { fmtBytes, fmtTime, StateBadge, stepOpLabel } from './ui';

export type RunSelection = { id: string; view: 'logs' | 'replay' };
const pageSize = 10;
const filters = { all: '全部', active: '进行中', failed: '失败', success: '成功', cancelled: '已取消', other: '其他' };

function group(state: string) {
  switch (state) {
    case 'running': case 'queued': case 'pending': case 'offered': case 'reconciling': return 'active';
    case 'failed': case 'partial_failed': return 'failed';
    case 'success': case 'succeeded': return 'success';
    case 'cancelled': return 'cancelled';
    default: return 'other';
  }
}

function trigger(key: string) {
  if (key.startsWith('on_success:')) return '自动复制';
  if (key.startsWith('repl:')) return '手动复制';
  if (key.startsWith('schedule:')) return '自动定时';
  return key.startsWith('manual:') ? '手动启动' : '其他触发';
}

function duration(run: RunDetail['run']) {
  if (!run.finishedAt || run.finishedAt < run.startedAt) return '—';
  const s = Math.floor((run.finishedAt - run.startedAt) / 1000);
  if (s < 60) return s ? `${s} 秒` : '不到 1 秒';
  const m = Math.floor(s / 60);
  return m < 60 ? `${m} 分 ${s % 60} 秒` : `${Math.floor(m / 60)} 小时 ${m % 60} 分`;
}

export default function RunHistory({ runs, ready, refresh, selection, onSelect }: {
  runs: RunItem[]; ready: boolean; refresh: () => void;
  selection?: RunSelection; onSelect: (selection?: RunSelection) => void;
}) {
  const [query, setQuery] = useState('');
  const [filter, setFilter] = useState<keyof typeof filters>('all');
  const [page, setPage] = useState(0);
  const list = useRef<HTMLDivElement>(null);
  const term = query.trim().toLowerCase();
  const found = runs.filter(r => [r.flowName, r.id, r.flowId].some(value => value.toLowerCase().includes(term)));
  const matches = found.filter(r => filter === 'all' || group(r.state) === filter);
  const last = Math.max(0, Math.ceil(matches.length / pageSize) - 1);
  const current = Math.min(page, last);
  const start = current * pageSize;
  function changePage(next: number) {
    setPage(next);
    list.current?.focus();
    list.current?.scrollIntoView({ block: 'start' });
  }

  return <>
    <div className="page-title">
      <div>
        <h2>运行记录</h2>
        <p className="page-subtitle">最近 100 次运行 · 查看备份结果、日志和当时的配置</p>
      </div>
      <button className="btn secondary" onClick={refresh}>刷新</button>
    </div>
    <section className="card run-history">
    {ready && !runs.length && <div className="empty-state">还没有运行记录。发布任务后可以手动跑一次，或者开启自动定时。</div>}
    {runs.length > 0 && <>
      <div className="space-between run-tools">
        <div className="row" role="group" aria-label="按运行状态筛选">
          {(Object.keys(filters) as (keyof typeof filters)[]).map(key => {
            const count = key === 'all' ? found.length : found.filter(r => group(r.state) === key).length;
            if (key === 'other' && !count && filter !== key) return null;
            return <button key={key} className="btn secondary sm" aria-pressed={filter === key}
              onClick={() => { setFilter(key); setPage(0); }}>{filters[key]} <span>{count}</span></button>;
          })}
        </div>
        <input className="compact" type="search" aria-label="搜索任务或运行编号" placeholder="任务名称、任务或运行编号"
          value={query} onChange={e => { setQuery(e.target.value); setPage(0); }} />
      </div>
      <div ref={list} tabIndex={-1} className="run-list" aria-label="运行列表" role="region">
        {!matches.length && <div className="empty-state">没有匹配的记录。 <button className="text-btn" onClick={() => {
          setFilter('all'); setQuery(''); setPage(0);
        }}>清空筛选</button></div>}
        {matches.slice(start, start + pageSize).map(run => <article className="run-row" key={run.id}>
          <div>
            <div className="row"><strong>{run.flowName}</strong><StateBadge state={run.state} /></div>
            <div className="mono-id">{run.id}</div>
          </div>
          <div>{fmtTime(run.startedAt)}
            <div className="muted">{trigger(run.triggerKey)} · 第 {run.flowRev} 版{run.finishedAt && ` · 用时 ${duration(run)}`}</div>
          </div>
          <div className="row">
            <button className="btn secondary sm" onClick={() => onSelect({ id: run.id, view: 'logs' })}>查看日志</button>
            <button className="btn secondary sm" onClick={() => onSelect({ id: run.id, view: 'replay' })}>当时配置</button>
          </div>
        </article>)}
      </div>
      {last > 0 && <div className="space-between mt-12">
        <span className="muted" role="status">第 {start + 1}–{Math.min(start + pageSize, matches.length)} 项，共 {matches.length} 项</span>
        <div className="row">
          <button className="btn secondary sm" disabled={!current} onClick={() => changePage(current - 1)}>上一页</button>
          <button className="btn secondary sm" disabled={current === last} onClick={() => changePage(current + 1)}>下一页</button>
        </div>
      </div>}
    </>}
    {selection && <RunDialog key={selection.id} selection={selection} onSelect={onSelect}
      onClose={() => { onSelect(); refresh(); }} />}
  </section></>;
}

function RunDialog({ selection, onSelect, onClose }: {
  selection: RunSelection; onSelect: (selection: RunSelection) => void; onClose: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const { id, view } = selection;
  useEffect(() => { dialog.current?.showModal(); }, []);
  return <dialog className="run-dialog" ref={dialog} aria-labelledby="run-title" onClose={onClose}>
    <div className="dialog-head">
      <h2 id="run-title">运行详情</h2>
      <button type="button" className="btn secondary sm" onClick={() => dialog.current?.close()}>关闭</button>
    </div>
    <div className="dialog-body">
      <div className="space-between run-tools">
        <div className="row">
          <button className="btn secondary sm" aria-pressed={view === 'logs'} onClick={() => onSelect({ id, view: 'logs' })}>运行日志</button>
          <button className="btn secondary sm" aria-pressed={view === 'replay'} onClick={() => onSelect({ id, view: 'replay' })}>当时配置</button>
        </div>
        <span className="mono-id">{id}</span>
      </div>
      <RunContent key={view} id={id} view={view} />
    </div>
  </dialog>;
}

function RunContent({ id, view }: RunSelection) {
  const [data, setData] = useState<RunDetail | RunReplay>();
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(true);
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let timer: number | undefined;
    async function read() {
      setBusy(true);
      try {
        const path = `/runs/${encodeURIComponent(id)}` + (view === 'replay' ? '/replay' : '');
        const result = await apiFetch<RunDetail | RunReplay>(path, { signal });
        if (signal.aborted) return;
        const matches = view === 'logs' ? 'run' in result && result.run.id === id : 'runId' in result && result.runId === id;
        if (!matches) throw new Error('返回的运行编号不匹配');
        setData(result);
        setError('');
        if ('run' in result && group(result.run.state) === 'active') timer = window.setTimeout(read, 4000);
      } catch (e) {
        if (!signal.aborted) setError((e as Error).message);
      } finally {
        if (!signal.aborted) setBusy(false);
      }
    }
    read();
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [id, view, revision]);

  return <>
    {error && <div className="banner warn" role="alert">{data ? '刷新失败，仍显示上次的内容：' : '读取失败：'}{error}</div>}
    <div className="space-between">
      <div className="row" role="status">
        {data ? <><strong>{data.flowName}</strong>{'run' in data && <StateBadge state={data.run.state} />}</> : busy && '正在读取…'}
      </div>
      <button className="btn secondary sm" disabled={busy} onClick={() => setRevision(r => r + 1)}>
        {error ? '重试' : view === 'logs' ? '刷新日志' : '刷新配置'}
      </button>
    </div>
    {data && ('run' in data ? <Logs detail={data} paused={!!error} /> : <Replay replay={data} />)}
  </>;
}

function Logs({ detail, paused }: { detail: RunDetail; paused: boolean }) {
  const { run, logs, attempts, stepRuns } = detail;
  const live = group(run.state) === 'active';
  const [issuesOnly, setIssuesOnly] = useState(false);
  const issues = logs.filter(l => ['warn', 'warning', 'error', 'fatal'].includes(l.level.toLowerCase()));
  const box = useRef<HTMLDivElement>(null);
  const follow = useRef(true);
  useLayoutEffect(() => {
    if (box.current && follow.current) box.current.scrollTop = box.current.scrollHeight;
  }, [logs, issuesOnly]);
  return <>
    <p className="hint">第 {run.flowRev} 版 · {trigger(run.triggerKey)} · {fmtTime(run.startedAt)} 开始
      {live ? (paused ? ' · 自动刷新已暂停' : ' · 每 4 秒刷新') : ` · 用时 ${duration(run)}`}</p>
    {attempts.map(a => {
      const result = a.result;
      const step = stepRuns.find(s => s.id === a.stepRunId)?.stepId;
      return <div key={a.id} className="run-attempt">
        <div className="row"><span>步骤 {step || a.stepRunId} · 第 {a.attemptNo} 次尝试</span><StateBadge state={a.state} /></div>
        {result?.safeMessage && <div>{result.safeMessage}</div>}
        {result?.batchId && <div className="muted-line">批次 <code>{result.batchId}</code> · {result.sourceRepoId} → {result.targetRepoId}</div>}
        {result?.snapshotId && <>
          <div>{result.complete ? '完整快照' : '不完整快照'} <code>{result.snapshotId}</code></div>
          <div className="muted">新增 {result.filesNew ?? 0} 个文件 · 修改 {result.filesChanged ?? 0} 个文件 · 新增数据 {fmtBytes(result.dataAddedBytes ?? 0)}</div>
        </>}
      </div>;
    })}
    <div className="space-between mt-12">
      <span className="muted">日志 {logs.length} 条 · 每次尝试最多显示前 500 条</span>
      <button className="btn secondary sm" aria-pressed={issuesOnly} onClick={() => { follow.current = true; setIssuesOnly(!issuesOnly); }}>
        只看警告和错误 ({issues.length})
      </button>
    </div>
    <div className="log-box mt-8" ref={box} tabIndex={0} onScroll={e => {
      const el = e.currentTarget;
      follow.current = el.scrollHeight - el.scrollTop - el.clientHeight < 24;
    }}>
      {(issuesOnly ? issues : logs).map(l => <div key={l.id}>
        <span className="mono-id">{fmtTime(l.createdAt)} {attempts.length > 1 && `${l.attemptId} `}#{l.seq} </span>
        <span data-level={l.level}>[{l.level}]</span> {l.message}
      </div>)}
      {issuesOnly ? !issues.length && '没有警告或错误' : !logs.length && (live ? '等待日志…' : '暂无日志')}
    </div>
  </>;
}

function Replay({ replay }: { replay: RunReplay }) {
  return <>
    <p className="hint">运行时使用第 {replay.pinnedFlowRev} 版{replay.configDrifted && `，当前已更新到第 ${replay.currentActiveRev} 版`}。只读查看，不会重新执行。</p>
    {replay.historicalSteps?.map(step => <div className="run-attempt" key={step.id}>
      <strong>{stepOpLabel(step.op)} · {step.id}</strong>
      <div>设备：{step.runnerId}{step.sourceId && ` · 来源：${step.sourceId}`}{step.targetId && ` · 目标：${step.targetId}`}</div>
      {step.op === 'capture' && step.config?.paths?.map((path, index) => <div key={index}>目录：<code>{path}</code></div>)}
      {!!step.requires?.length && <div>前置步骤：{step.requires.join('、')}</div>}
    </div>)}
    <details>
      <summary>查看配置和尝试记录原文</summary>
      <div className="mono-id">校验码：{replay.digest}</div>
      <pre className="json-box">{JSON.stringify({ steps: replay.historicalSteps, attempts: replay.attempts }, null, 2)}</pre>
    </details>
  </>;
}
