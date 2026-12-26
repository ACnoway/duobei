import { useEffect, useRef, useState } from 'react';
import { apiFetch } from './api';
import type { Locations } from './CloudConnection';
import LocalAccess, { localRoot } from './LocalAccess';
import RepositoryFolders from './RepositoryFolders';

export default function SourcePicker({ paths, initialRoots, onChange }: {
  paths: string; initialRoots: string[]; onChange: (next: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [duplicate, setDuplicate] = useState(false);
  const [roots, setRoots] = useState<string[]>();
  const lines = paths.split('\n').map(line => line.trim()).filter(Boolean);
  const outside = lines.find(path => !localRoot(roots ?? initialRoots, path));
  return <div className="row source-picker">
    <button type="button" className="btn secondary" onClick={() => { setDuplicate(false); setOpen(true); }}>选择备份目录</button>
    {duplicate && <span role="status" className="muted">这个目录已在列表中</span>}
    {outside && <span className="hint">未找到「{outside}」的读取授权。请在「选择备份目录」中确认或添加备份源，只需一次。</span>}
    {open && <SourceDialog suggestion={outside || ''} onRoots={setRoots} onClose={() => setOpen(false)} onPick={path => {
      if (lines.includes(path)) setDuplicate(true);
      else onChange([paths.trimEnd(), path].filter(Boolean).join('\n'));
      setOpen(false);
    }} />}
  </div>;
}

function SourceDialog({ onPick, onClose, suggestion, onRoots }: {
  onPick: (path: string) => void; onClose: () => void; suggestion: string; onRoots: (roots: string[]) => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [locations, setLocations] = useState<Locations>();
  const [selection, setSelection] = useState('');
  const [error, setError] = useState('');
  const roots = locations?.sourceRoots ?? [];
  const root = roots.includes(selection) ? selection : roots[0];
  useEffect(() => {
    dialog.current?.showModal();
    const controller = new AbortController();
    const { signal } = controller;
    apiFetch<Locations>('/repository-locations', { signal }).then(data => {
      if (signal.aborted) return;
      setLocations(data); onRoots(data.sourceRoots ?? []);
      setSelection(localRoot(data.sourceRoots ?? [], suggestion) || '');
    }).catch(e => { if (!signal.aborted) setError(e.message); });
    return () => controller.abort();
  }, []);
  return <dialog ref={dialog} className="repo-dialog" aria-labelledby="source-title" onClose={onClose} onChange={e => e.stopPropagation()}>
    <div className="dialog-head">
      <h2 id="source-title">选择要备份的目录</h2>
      <button type="button" className="btn secondary sm" onClick={onClose}>取消</button>
    </div>
    <div className="dialog-body">
      <p className="hint">这里是运行面板的设备，不是浏览器所在的电脑。Docker 部署只显示容器能访问的目录。</p>
      {error ? <p role="alert">读取失败：{error}</p> : !locations ? <p role="status">正在读取备份源…</p> : <>
        <LocalAccess kind="source" locations={locations} suggestion={suggestion} onRefresh={(next, granted) => {
          setLocations(next); onRoots(next.sourceRoots); setSelection(granted);
        }} />
        {!root ? <p className="banner warn">还没有可选目录，请先添加备份源。</p> : <>
          <label>从这里开始浏览<select value={root} onChange={e => setSelection(e.target.value)}>
            {roots.map(path => <option key={path}>{path}</option>)}
          </select></label>
          <RepositoryFolders key={root} root={root} cloud={false} source repos={[]} onPick={onPick} onCancel={onClose} />
        </>}
      </>}
    </div>
  </dialog>;
}
