import { useEffect, useRef, useState } from 'react';
import { apiFetch } from './api';
import RepositoryFolders from './RepositoryFolders';

export default function SourcePicker({ paths, onChange }: { paths: string; onChange: (next: string) => void }) {
  const [open, setOpen] = useState(false);
  const [duplicate, setDuplicate] = useState(false);
  return <div className="row source-picker">
    <button type="button" className="btn secondary" onClick={() => { setDuplicate(false); setOpen(true); }}>选择备份目录</button>
    {duplicate && <span role="status" className="muted">这个目录已在列表中</span>}
    {open && <SourceDialog onClose={() => setOpen(false)} onPick={path => {
      if (paths.split('\n').some(line => line.trim() === path)) setDuplicate(true);
      else onChange([paths.trimEnd(), path].filter(Boolean).join('\n'));
      setOpen(false);
    }} />}
  </div>;
}

function SourceDialog({ onPick, onClose }: { onPick: (path: string) => void; onClose: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [roots, setRoots] = useState<string[]>();
  const [selection, setSelection] = useState('');
  const [error, setError] = useState('');
  const root = selection || roots?.[0];
  useEffect(() => {
    dialog.current?.showModal();
    const controller = new AbortController();
    const { signal } = controller;
    apiFetch<{ sourceRoots: string[] }>('/repository-locations', { signal }).then(data => {
      if (!signal.aborted) setRoots(data.sourceRoots ?? []);
    }).catch(e => { if (!signal.aborted) setError(e.message); });
    return () => controller.abort();
  }, []);
  return <dialog ref={dialog} className="repo-dialog" aria-labelledby="source-title" onClose={onClose} onChange={e => e.stopPropagation()}>
    <div className="space-between section-head">
      <h2 id="source-title">选择要备份的目录</h2>
      <button type="button" className="btn secondary sm" onClick={onClose}>取消</button>
    </div>
    <p className="hint">这里是运行面板的设备，不是浏览器所在的电脑。Docker 部署只显示容器能访问的目录。</p>
    {error ? <p role="alert">读取失败：{error}</p> : !roots ? <p role="status">正在读取允许范围…</p> : !root ?
      <p className="banner warn">请先启用本机并设置 DUOBEI_ALLOWED_SOURCES。Docker 还需将源目录只读映射到容器内。</p> : <>
        <label>允许备份的范围<select value={root} onChange={e => setSelection(e.target.value)}>
          {roots.map(path => <option key={path}>{path}</option>)}
        </select></label>
        <RepositoryFolders key={root} root={root} cloud={false} source repos={[]} onPick={onPick} onCancel={onClose} />
      </>}
  </dialog>;
}
