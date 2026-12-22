import { useEffect, useState } from 'react';
import { apiFetch, SnapshotReplica } from './api';
import { fmtTime, formatLabel, StateBadge } from './ui';

const pageSize = 10;

export default function SnapshotList({ repoId, onRestore }: { repoId: string; onRestore: (id: string) => void }) {
  const [items, setItems] = useState<SnapshotReplica[]>();
  const [query, setQuery] = useState('');
  const [page, setPage] = useState(0);
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState('');
  const [attempt, setAttempt] = useState(0);
  const path = `/repositories/${repoId}/snapshots`;

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    apiFetch<{ items: SnapshotReplica[] }>(path, { signal })
      .then(data => { if (!signal.aborted) setItems(data.items); })
      .catch(e => { if (!signal.aborted) setError(e.message); })
      .finally(() => { if (!signal.aborted) setBusy(false); });
    return () => controller.abort();
  }, [path, attempt]);

  async function refreshIndex() {
    setError('');
    setBusy(true);
    try {
      const data = await apiFetch<{ items: SnapshotReplica[] }>(`${path}/refresh`, { method: 'POST' });
      setItems(data.items);
      setPage(0);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  const term = query.trim().toLowerCase();
  const matches = (items ?? []).filter(s => !term || s.locator.toLowerCase().includes(term));
  const start = page * pageSize;
  return (
    <div className="inset snapshot-list">
      <div className="space-between">
        <strong>快照列表{items && ` · ${items.length} 份`}</strong>
        <div className="row">
          {!!items?.length && <input type="search" className="compact" aria-label="搜索快照编号" placeholder="搜索快照编号" value={query} onChange={e => { setPage(0); setQuery(e.target.value); }} />}
          {items && <button className="btn secondary sm" disabled={busy} onClick={refreshIndex}>重新读取仓库</button>}
        </div>
      </div>
      {busy && <p role="status" className="muted mb-0">正在读取快照…</p>}
      {error && <div role="alert" className="banner warn mt-8 mb-0 space-between">
        {items ? '刷新失败，仍显示上次的索引：' : '读取失败：'}{error}
        {!items && <button className="btn secondary sm" onClick={() => { setBusy(true); setError(''); setAttempt(n => n + 1); }}>重试</button>}
      </div>}
      {items && !busy && !matches.length && <p role="status" className="muted mb-0">{term ? '没有匹配的快照，请更换编号或清空搜索。' : '还没有快照'}</p>}
      {matches.slice(start, start + pageSize).map(s => (
        <div className="snapshot-item" key={s.id}>
          <div>
            <strong>{fmtTime(s.capturedAt)}</strong>
            <div className="muted">{formatLabel(s.format)} · <code>{s.locator}</code></div>
          </div>
          <div className="row">
            <span className={`badge ${s.complete ? 'ok' : 'danger'}`}>{s.complete ? '完整' : '不完整'}</span>
            <StateBadge state={s.state} />
          </div>
          {s.format === 'restic' && s.state !== 'forgotten' && (
            <button className="btn secondary sm" disabled={busy} onClick={() => onRestore(s.id)}>恢复此版本</button>
          )}
        </div>
      ))}
      {matches.length > pageSize && <div className="space-between mt-8">
        <span className="muted" role="status">第 {start + 1}–{Math.min(start + pageSize, matches.length)} 项，共 {matches.length} 项</span>
        <div className="row">
          <button className="btn secondary sm" disabled={!page} onClick={() => setPage(page - 1)}>上一页</button>
          <button className="btn secondary sm" disabled={start + pageSize >= matches.length} onClick={() => setPage(page + 1)}>下一页</button>
        </div>
      </div>}
    </div>
  );
}
