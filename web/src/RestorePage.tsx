import { useEffect, useRef, useState } from 'react';
import { apiFetch, JobItem, newIdempotencyKey, RepoItem, SnapshotReplica } from './api';
import { fmtTime, formatLabel, provenanceLabel, StateBadge } from './ui';
import SnapshotBrowser from './SnapshotBrowser';
import { cloudRootDenied } from './FailedCopies';

export type RestoreSource = { repoId: string; replicaId?: string };
type Props = {
  active: boolean;
  ready: boolean;
  locked: boolean;
  repos: RepoItem[];
  source: RestoreSource;
  onSelect: (source: RestoreSource) => void;
  onRepositories: () => void;
};

type Submission = { repo: RepoItem; snapshot: SnapshotReplica; targetDir: string };
type Tracking = { label: string; targetDir: string; job?: JobItem; error?: string };

function snapshotLabel(s: SnapshotReplica) {
  return `${fmtTime(s.capturedAt)} · ${s.locator.slice(0, 10)}`;
}

// Keep the job independent of the current picker, including while changing tabs.
export default function RestorePage({ active, ready, locked, repos, source, onSelect, onRepositories }: Props) {
  const [tracking, setTracking] = useState<Tracking>();
  const previous = useRef<{ body: string; key: string }>();
  const status = useRef<HTMLElement>(null);
  const job = tracking?.job;
  const running = job?.state === 'running' || job?.state === 'queued';
  const busy = running || (!!tracking && !job && !tracking.error);
  const repo = repos.find(r => r.id === source.repoId);

  useEffect(() => {
    if (!active || !running || !job || tracking?.error) return;
    const controller = new AbortController();
    const { signal } = controller;
    const id = job.id;
    let timer: number;
    async function poll() {
      try {
        const current = await apiFetch<JobItem>(`/jobs/${id}`, { signal });
        if (signal.aborted) return;
        setTracking(old => old && { ...old, job: current });
        if (current.state === 'running' || current.state === 'queued') {
          timer = window.setTimeout(poll, 2000);
        }
      } catch (e) {
        if (!signal.aborted) setTracking(old => old && { ...old, error: `未能查询状态：${(e as Error).message}` });
      }
    }
    poll();
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [active, running, job?.id, tracking?.error]);

  async function submit({ repo, snapshot, targetDir }: Submission) {
    if (busy || locked) return;
    const body = { repoId: repo.id, replicaId: snapshot.id, snapshotId: snapshot.locator, targetDir };
    const fingerprint = JSON.stringify(body);
    // Reuse the key if the server accepted the request but its response was lost.
    if (previous.current?.body !== fingerprint) previous.current = { body: fingerprint, key: newIdempotencyKey() };
    const info = { label: `${repo.name} · ${snapshotLabel(snapshot)}`, targetDir };
    setTracking(info);
    window.requestAnimationFrame(() => status.current?.focus());
    try {
      const { jobId } = await apiFetch<{ jobId: string }>('/restores', {
        method: 'POST', body, idempotencyKey: previous.current.key,
      });
      previous.current = undefined;
      setTracking({ ...info, job: { id: jobId, kind: 'restore', state: 'running' } });
    } catch (e) {
      setTracking({ ...info, error: `未能确认恢复请求：${(e as Error).message}` });
    }
  }

  if (!active) return null;
  return (
    <>
      <div className="page-title">
        <h2>恢复数据</h2>
        <p className="page-subtitle">选好备份版本后，可以下载单个文件，也可以将整份快照恢复到服务器上的空目录。</p>
      </div>
      {tracking && (
        <section className="card restore-job" aria-live="polite" ref={status} tabIndex={-1}>
          <div className="row">
            <h3>最近一次整份恢复</h3>
            {job ? <StateBadge state={job.state} /> : !tracking.error && '正在提交…'}
            {job && <span className="mono-id">作业编号：{job.id}</span>}
          </div>
          <p className="muted">{tracking.label} → <code>{tracking.targetDir}</code></p>
          {(tracking.error || job?.error) && (
            <div className="banner danger space-between mb-0" role="alert">
              {tracking.error || job?.error?.message || '恢复失败'}
              {running && <button className="btn secondary sm" onClick={() => setTracking({ ...tracking, error: undefined })}>重新查询</button>}
            </div>
          )}
        </section>
      )}
      {ready && repos.length === 0 ? (
        <section className="card space-between">
          <span>还没有仓库。可以先导入已有的 Restic 仓库。</span>
          <button className="btn" onClick={onRepositories}>前往存储仓库</button>
        </section>
      ) : (
        <section className="card restore-source">
          <h3>选择备份版本</h3>
          <div className="grid-2">
            <div>
              <label htmlFor="restore-repo">存储仓库</label>
              <select id="restore-repo" value={repo?.id ?? ''} onChange={e => onSelect({ repoId: e.target.value })}>
                <option value="">请选择仓库</option>
                {repos.map(r => <option key={r.id} value={r.id}>{r.name}</option>)}
              </select>
            </div>
            {repo ? (
              <Versions key={repo.id} repo={repo} replicaId={source.replicaId}
                onSelect={id => onSelect({ repoId: repo.id, replicaId: id })}
                locked={locked} busy={busy} submit={submit} />
            ) : (
              <div>
                <label htmlFor="restore-version">备份时间与编号</label>
                <select id="restore-version" disabled><option>请先选择仓库</option></select>
              </div>
            )}
          </div>
          {ready && source.repoId && !repo && <p role="alert">原仓库已不可用，请重新选择。</p>}
        </section>
      )}
    </>
  );
}

type Actions = { locked: boolean; busy: boolean; submit: (request: Submission) => void };

function Versions({ repo, replicaId, onSelect, ...actions }: Actions & {
  repo: RepoItem; replicaId?: string; onSelect: (id: string) => void;
}) {
  const [items, setItems] = useState<SnapshotReplica[]>();
  const [error, setError] = useState('');
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    apiFetch<{ items: SnapshotReplica[] }>(`/repositories/${repo.id}/snapshots`, { signal })
      .then(res => { if (!signal.aborted) setItems(res.items.filter(s => s.repoId === repo.id)); })
      .catch(e => { if (!signal.aborted) setError(e.message); });
    return () => controller.abort();
  }, [repo.id, attempt]);

  function reload() {
    setItems(undefined);
    setError('');
    setAttempt(n => n + 1);
  }
  if (error) return <div className="row" role="alert">读取失败：{error}<button className="btn secondary sm" onClick={reload}>重试</button></div>;
  if (!items) return <p className="muted" role="status">正在读取快照…</p>;
  if (!items.length) return <div className="row" role="status">仓库索引中还没有快照。<button className="btn secondary sm" onClick={reload}>刷新列表</button></div>;

  // An explicit choice (especially a link from the repository) must never fall back to another version.
  const online = (s: SnapshotReplica) => s.format === 'restic' && s.state !== 'forgotten';
  const snapshot = replicaId ? items.find(s => s.id === replicaId)
    : items.find(s => online(s) && s.complete) ?? items.find(online) ?? items[0];
  return (
    <>
      <div>
        <label htmlFor="restore-version">备份时间与编号 · 共 {items.length} 个版本</label>
        <select id="restore-version" value={snapshot?.id ?? ''} onChange={e => onSelect(e.target.value)}>
          {!snapshot && <option value="" disabled>原版本已不可用，请重新选择</option>}
          {items.map(s => <option key={s.id} value={s.id}>{snapshotLabel(s)} · {formatLabel(s.format)}{s.state === 'forgotten' ? '（已清理）' : !s.complete ? '（可能不完整）' : ''}</option>)}
        </select>
      </div>
      {!replicaId && snapshot !== items[0] && <p className="restore-wide hint" role="status">已跳过较新的不可直接恢复或不完整版本，请核对所选时间与编号。</p>}
      {snapshot && <SnapshotActions key={snapshot.id} snapshot={snapshot} repo={repo} {...actions} />}
    </>
  );
}

function SnapshotActions({ repo, snapshot, locked, busy, submit }: Actions & { repo: RepoItem; snapshot: SnapshotReplica }) {
  const [mode, setMode] = useState<'files' | 'whole'>();
  const [target, setTarget] = useState('');
  if (cloudRootDenied(repo)) return <p className="restore-wide banner warn" role="status">网盘目录授权已移除。当前仅能查看索引，请先恢复原位置的授权。</p>;
  if (snapshot.state === 'forgotten') return <p className="restore-wide muted" role="status">这个版本已清理，请选择其他版本。</p>;
  if (snapshot.format !== 'restic') return <p className="restore-wide muted" role="status">离线归档需要先检查空间并解包，不能在这里直接浏览或恢复。</p>;
  return (
    <div className="restore-wide">
      <div className="space-between restore-summary">
        <div className="row">
          <StateBadge state={snapshot.state} />
          <span className="muted">{provenanceLabel(snapshot.provenance)}</span>
          <code>{snapshot.locator}</code>
        </div>
        <div className="row">
          <button className={`btn ${mode === 'whole' ? 'secondary' : ''}`} disabled={locked} aria-pressed={mode === 'files'} onClick={() => setMode('files')}>浏览文件</button>
          <button className={`btn ${mode === 'whole' ? '' : 'secondary'}`} disabled={locked} aria-pressed={mode === 'whole'} onClick={() => setMode('whole')}>整份恢复</button>
        </div>
      </div>
      {!snapshot.complete && <p className="banner warn mt-8" role="status">这次备份可能不完整，请先核对需要的文件。</p>}
      {!locked && mode === 'files' && <SnapshotBrowser replicaId={snapshot.id} />}
      {!locked && mode === 'whole' && (
        <form className="restore-panel" onSubmit={e => {
          e.preventDefault();
          if (target.trim()) submit({ repo, snapshot, targetDir: target });
        }}>
          <label htmlFor="restore-target">服务器上的目标空目录</label>
          <input id="restore-target" value={target} onChange={e => setTarget(e.target.value)} required disabled={busy} placeholder="例如 /var/lib/duobei/restores/site-v1" />
          <p className="hint">目录须在允许的恢复范围内。为避免覆盖，目录非空时服务器会拒绝恢复。</p>
          {target.trim() && <p className="restore-confirm">将「{repo.name}」的 {snapshotLabel(snapshot)} 整份恢复到 <code>{target}</code></p>}
          <button className="btn" type="submit" disabled={busy || !target.trim()}>{busy ? '已有恢复作业待确认' : '确认整份恢复'}</button>
        </form>
      )}
    </div>
  );
}
