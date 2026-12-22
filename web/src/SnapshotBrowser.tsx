import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { apiFetch, getCsrfToken } from './api';
import { fmtBytes } from './ui';

type Entry = { name: string; type: string; path: string; size?: number };
type Page = { items: Entry[]; total: number; nextCursor: number };
type Position = { path: string; cursor: number };
const root = { path: '/', cursor: 0 };
const limit = 50;

export default function SnapshotBrowser({ replicaId }: { replicaId: string }) {
  // Remember the page of each parent, not just its path.
  const [stack, setStack] = useState<Position[]>([root]);
  const current = stack[stack.length - 1];
  const parents = stack.slice(0, -1);
  const heading = useRef<HTMLDivElement>(null);
  useEffect(() => { heading.current?.focus(); }, [stack]);
  return (
    <section className="restore-panel" aria-label="快照文件">
      <div className="space-between">
        <div className="row" ref={heading} tabIndex={-1}><strong>当前目录</strong><code>{current.path}</code></div>
        {!!parents.length && (
          <div className="row">
            <button className="btn secondary sm" onClick={() => setStack(parents)}>返回上一级</button>
            <button className="btn secondary sm" onClick={() => setStack([root])}>回到根目录</button>
          </div>
        )}
      </div>
      <Directory key={`${current.path}:${current.cursor}`} replicaId={replicaId} position={current}
        open={path => setStack([...stack, { path, cursor: 0 }])}
        turn={cursor => setStack([...parents, { ...current, cursor }])} />
    </section>
  );
}

function Directory({ replicaId, position, open, turn }: {
  replicaId: string; position: Position; open: (path: string) => void; turn: (cursor: number) => void;
}) {
  const { path, cursor } = position;
  const [page, setPage] = useState<Page>();
  const [error, setError] = useState('');
  const [attempt, setAttempt] = useState(0);
  const [downloading, setDownloading] = useState('');
  const [downloadError, setDownloadError] = useState('');
  const transfer = useRef<AbortController>();

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const query = new URLSearchParams({ scope: 'children', path, cursor: String(cursor), limit: String(limit) });
    apiFetch<Page>(`/replicas/${replicaId}/entries?${query}`, { signal })
      .then(data => { if (!signal.aborted) setPage(data); })
      .catch(e => { if (!signal.aborted) setError(e.message); });
    return () => controller.abort();
  }, [replicaId, path, cursor, attempt]);

  // Cancel before the next selection is painted, even if a response is already buffered.
  useLayoutEffect(() => () => transfer.current?.abort(), []);
  async function download(entry: Entry) {
    if (transfer.current) return;
    const controller = new AbortController();
    transfer.current = controller;
    setDownloading(entry.path);
    setDownloadError('');
    try {
      const response = await fetch('/api/v1/downloads', {
        method: 'POST', signal: controller.signal, credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': getCsrfToken() },
        body: JSON.stringify({ replicaId, filePath: entry.path }),
      });
      if (!response.ok) {
        const detail = await response.json().catch(() => null);
        throw new Error(detail?.message || `HTTP ${response.status}`);
      }
      const blob = await response.blob();
      if (controller.signal.aborted) return;
      // Restic can fail after the streaming response already sent HTTP 200.
      if (blob.size !== (entry.size ?? 0)) throw new Error('接收的文件大小与快照不符，未保存，请重试。');
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = entry.name;
      link.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch (e) {
      if (!controller.signal.aborted) setDownloadError(`下载「${entry.name}」失败：${(e as Error).message}`);
    } finally {
      transfer.current = undefined;
      setDownloading('');
    }
  }

  if (error) return (
    <div role="alert" className="banner danger space-between mt-8 mb-0">
      无法读取目录：{error}
      <div className="row">
        {cursor > 0 && <button className="btn secondary sm" onClick={() => turn(Math.max(0, cursor - limit))}>上一页</button>}
        <button className="btn secondary sm" onClick={() => { setError(''); setAttempt(n => n + 1); }}>重试</button>
      </div>
    </div>
  );
  if (!page) return <p role="status" className="muted">正在读取目录…</p>;
  if (!page.total) return <p role="status" className="muted">这个目录是空的。</p>;
  return (
    <>
      <div className="space-between mt-8">
        <span className="muted" role="status">第 {cursor + 1}–{cursor + page.items.length} 项，共 {page.total} 项</span>
        {(cursor > 0 || page.nextCursor > 0) && (
          <div className="row">
            <button className="btn secondary sm" disabled={!cursor} onClick={() => turn(Math.max(0, cursor - limit))}>上一页</button>
            <button className="btn secondary sm" disabled={!page.nextCursor} onClick={() => turn(page.nextCursor)}>下一页</button>
          </div>
        )}
      </div>
      {downloading && <div className="row muted mt-8" role="status">正在接收 {downloading}，离开当前列表将取消下载。<button className="btn secondary sm" onClick={() => transfer.current?.abort()}>取消下载</button></div>}
      {downloadError && <p role="alert" className="banner danger mt-8">{downloadError}</p>}
      <ul className="restore-files">
        {page.items.map(entry => (
          <li key={entry.path}>
            <span className="badge">{entry.type === 'dir' ? '目录' : entry.type === 'file' ? '文件' : entry.type === 'symlink' ? '链接' : '其他'}</span>
            <bdi>{entry.name}</bdi>
            {entry.type === 'file' ? (
              <>
                <span className="muted">{fmtBytes(entry.size ?? 0)}</span>
                <button className="btn secondary sm" disabled={!!downloading} aria-label={`下载 ${entry.name}`} onClick={() => download(entry)}>
                  {downloading === entry.path ? '接收中…' : '下载'}
                </button>
              </>
            ) : entry.type === 'dir' ? (
              <button className="btn secondary sm" aria-label={`打开 ${entry.name}`} onClick={() => open(entry.path)}>打开</button>
            ) : <span className="muted">仅展示</span>}
          </li>
        ))}
      </ul>
    </>
  );
}
