import { useEffect, useRef, useState } from 'react';
import { apiFetch } from './api';
import { StateBadge, syncModeLabel } from './ui';

export type SyncJob = {
  id: string; name: string; engine: string; mode: 'copy' | 'mirror'; sourcePath: string; targetPath: string;
  state: string; cryptEnabled: boolean;
};
type Preview = Pick<SyncJob, 'mode' | 'sourcePath' | 'targetPath' | 'engine'> & {
  digest: string; toCopy: string[] | null; toUpdate: string[] | null; toDelete: string[] | null;
};

function Files({ label, items, expanded }: { label: string; items: string[] | null; expanded?: boolean }) {
  const [limit, setLimit] = useState(50);
  if (!items?.length) return null;
  return <details open={expanded} className="sync-files">
    <summary>{label} · {items.length} 项</summary>
    <ol>{items.slice(0, limit).map(path => <li key={path}><code>{path}</code></li>)}</ol>
    {items.length > limit && <button className="text-btn" onClick={() => setLimit(n => n + 50)}>再显示 50 项</button>}
  </details>;
}

export default function SyncReview({ jobs, onDone }: { jobs: SyncJob[]; onDone: () => void }) {
  const [selected, setSelected] = useState<SyncJob>();
  return <section className="card">
    <h3>文件直接同步（Rclone / Rsync）</h3>
    <p className="hint">直接同步不会保存历史版本。仅复制也可能覆盖同名文件；镜像还会删除目标中多出的文件。</p>
    {!jobs.length && <div className="empty-state">还没有文件同步任务。</div>}
    {jobs.map(job => <div className="list-entry space-between" key={job.id}>
      <div className="sync-paths">
        <div className="row"><strong>{job.name}</strong><StateBadge state={job.state} />
          <span className={`badge ${job.mode === 'mirror' ? 'warn' : ''}`}>{syncModeLabel(job.mode)}</span>
          <span className="muted">{job.engine}</span>
        </div>
        <div>来源：<code>{job.sourcePath}</code></div>
        <div>目标：<code>{job.targetPath}</code></div>
      </div>
      {job.cryptEnabled ? <span className="badge warn">加密同步暂不可用</span> :
        <button className="btn secondary sm" onClick={() => setSelected(job)}>预览差异</button>}
    </div>)}
    {selected && <ReviewDialog job={selected} onClose={() => setSelected(undefined)} onDone={onDone} />}
  </section>;
}

function ReviewDialog({ job, onClose, onDone }: { job: SyncJob; onClose: () => void; onDone: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [preview, setPreview] = useState<Preview>();
  const [error, setError] = useState('');
  const [confirmed, setConfirmed] = useState(false);
  const [executing, setExecuting] = useState(false);
  // Only request a preview on explicit selection, not on a background refresh.
  useEffect(() => {
    dialog.current?.showModal();
    const controller = new AbortController();
    const { signal } = controller;
    const timer = window.setTimeout(async () => {
      try {
        const data = await apiFetch<Preview>(`/sync-jobs/${job.id}/preview`, { method: 'POST', signal });
        if (signal.aborted) return;
        if (data.sourcePath !== job.sourcePath || data.targetPath !== job.targetPath || data.engine !== job.engine ||
          data.mode !== job.mode || !['copy', 'mirror'].includes(data.mode) || !/^[0-9a-f]{64}$/.test(data.digest) ||
          ![data.toCopy, data.toUpdate, data.toDelete].every(files => files === null || (Array.isArray(files) && files.every(p => typeof p === 'string'))) ||
          (data.mode === 'copy' && data.toDelete?.length)) throw new Error('任务已变化或预览不完整，请刷新后再试。');
        setPreview(data);
      } catch (e) { if (!signal.aborted) setError((e as Error).message); }
    }, 0);
    return () => { window.clearTimeout(timer); controller.abort(); };
  }, [job]);

  async function execute() {
    if (!preview || executing || !confirmed) return;
    setExecuting(true);
    try {
      const result = await apiFetch<{ mode: string }>(`/sync-jobs/${job.id}/execute`, {
        method: 'POST', body: { confirmedDigest: preview.digest },
      });
      if (result.mode !== preview.mode) throw new Error();
      onClose(); onDone();
    } catch (err) {
      setPreview(undefined); setConfirmed(false); setExecuting(false);
      setError((err as { code?: string }).code === 'MIRROR_PREVIEW_STALE'
        ? '文件已变化，本次镜像未执行。请关闭窗口，重新预览差异。'
        : '未能确认同步成功。请先核对目标文件和任务状态，再重新预览。');
    }
  }

  const copy = preview?.toCopy?.length ?? 0, update = preview?.toUpdate?.length ?? 0, remove = preview?.toDelete?.length ?? 0;
  return <dialog ref={dialog} className="repo-dialog" aria-labelledby="sync-heading" onClose={onClose} onCancel={e => { if (executing) e.preventDefault(); }}>
    <div className="dialog-head">
      <h2 id="sync-heading">核对同步内容</h2>
      <button type="button" className="btn secondary sm" disabled={executing} onClick={onClose}>关闭</button>
    </div>
    <div className="dialog-body">
      <div className="sync-paths">
        <strong>{job.name} · {syncModeLabel(job.mode)}</strong>
        <div>来源：<code>{job.sourcePath}</code></div>
        <div>目标：<code>{job.targetPath}</code></div>
      </div>
      {error ? <p role="alert" className="banner warn mt-12 mb-0">{error}</p> : !preview ? <p role="status">正在核对源和目标文件…</p> : <>
        <p role="status">新增 {copy} 项 · 覆盖 {update} 项 · 删除 {remove} 项</p>
        {copy + update + remove === 0 ? <p className="hint mb-0">没有需要同步的文件。</p> : <>
          <p className={`banner ${remove ? 'danger' : 'warn'}`}>{remove ? '这些文件将从目标目录删除。' : '目标中的同名文件可能被覆盖。'}同步不提供撤销，请先保留独立备份。</p>
          <Files items={preview.toDelete} label="将删除的目标文件" expanded />
          <Files items={preview.toUpdate} label="将覆盖的目标文件" />
          <Files items={preview.toCopy} label="将新增的文件" />
          <p className="hint">{job.mode === 'mirror' ? '镜像执行前会再次比对，差异变化须重新预览。' : '仅复制按执行时的文件状态同步，实际变化可能不同。'}校验码：<code>{preview.digest.slice(0, 14)}</code></p>
          <label className="agent-verify"><input type="checkbox" checked={confirmed} disabled={executing} onChange={e => setConfirmed(e.target.checked)} />
            我已核对目标和文件清单{remove > 0 && `，同意删除 ${remove} 项`}
          </label>
        </>}
      </>}
    </div>
    {preview && copy + update + remove > 0 && !error && (
      <div className="dialog-foot">
        <button type="button" className={`btn block ${remove ? 'danger' : ''}`} disabled={!confirmed || executing} onClick={execute}>
          {executing ? '正在同步…' : remove ? `确认同步并删除 ${remove} 项` : '确认同步'}
        </button>
      </div>
    )}
  </dialog>;
}
