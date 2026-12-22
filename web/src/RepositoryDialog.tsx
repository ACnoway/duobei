import { FormEvent, useEffect, useRef, useState } from 'react';
import { apiFetch, newIdempotencyKey, NodeItem, RepoItem } from './api';
import RepositoryFolders from './RepositoryFolders';

interface Locations {
  localRoots: string[];
  rcloneRoots: string[];
  rcloneAvailable: boolean;
}

export default function RepositoryDialog({ local, repos, onClose, onSaved }: {
  local: NodeItem; repos: RepoItem[]; onClose: () => void; onSaved: (message: string) => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [locations, setLocations] = useState<Locations>();
  const [loadError, setLoadError] = useState('');
  const [retry, setRetry] = useState(0);
  const [cloud, setCloud] = useState(false);
  const [root, setRoot] = useState('');
  const [busy, setBusy] = useState(false);
  const [browsing, setBrowsing] = useState(false);
  useEffect(() => { dialog.current?.showModal(); }, []);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    apiFetch<Locations>('/repository-locations', { signal }).then(data => {
      if (!signal.aborted) setLocations(data);
    }).catch(e => { if (!signal.aborted) setLoadError(e.message); });
    return () => controller.abort();
  }, [retry]);

  const roots = (cloud ? locations?.rcloneRoots : locations?.localRoots) ?? [];
  const selected = root || roots[0];
  return <dialog ref={dialog} className="repo-dialog" aria-labelledby="repo-title" onClose={onClose}
    onCancel={e => { if (busy || browsing) e.preventDefault(); if (browsing) setBrowsing(false); }}>
    <div className="space-between section-head">
      <h2 id="repo-title">添加仓库</h2>
      <button className="btn secondary sm" disabled={busy} onClick={() => dialog.current?.close()}>关闭</button>
    </div>
    <fieldset disabled={busy}>
      {!browsing && <>
        <h3>1. 备份存到哪里？</h3>
        <div className="agent-platforms">
          <button type="button" aria-pressed={!cloud} onClick={() => { if (cloud) { setCloud(false); setRoot(''); } }}>
            <strong>设备硬盘</strong><span>本机磁盘、外接硬盘、已挂载的 NAS</span>
          </button>
          <button type="button" aria-pressed={cloud} onClick={() => { if (!cloud) { setCloud(true); setRoot(''); } }}>
            <strong>远端网盘</strong><span>OneDrive、S3、WebDAV 等 Rclone 连接</span>
          </button>
        </div>
      </>}
      {!locations && !loadError && <p role="status">读取存储位置…</p>}
      {loadError && <div role="alert" className="banner warn space-between">{loadError}
        <button type="button" className="btn secondary sm" onClick={() => { setLoadError(''); setRetry(n => n + 1); }}>重试</button>
      </div>}
      {locations && <>
        {!browsing && !cloud && <p className="hint">当前设备：{local.name}（面板本机）。其他 Agent 暂不支持直接写入，可先将共享盘挂载到本机。</p>}
        {cloud && !locations.rcloneAvailable ? <div className="banner warn">面板本机缺少 Rclone，请先安装后再添加网盘。</div>
          : !roots.length ? <div className="empty-state">{cloud ? '还没有授权给面板的网盘。' : '还没有允许存放备份的硬盘目录。'}</div>
          : <label>{cloud ? '已授权网盘' : '硬盘目录'}
            <select value={selected} onChange={e => { setBrowsing(false); setRoot(e.target.value); }}>
              {roots.map(path => <option key={path} value={path}>{path}</option>)}
            </select>
          </label>}
        {!browsing && <details open={!roots.length || (cloud && !locations.rcloneAvailable)} key={String(cloud)}>
          <summary>{cloud ? '如何接入其他网盘？' : '如何添加其他硬盘？'}</summary>
          {cloud ? <p className="hint">用服务账户运行 <code>rclone config</code> 配置网盘，在网盘上准备专用目录。设置 <code>DUOBEI_RCLONE_ROOTS=drive:backups</code>，将 drive 和 backups 换成实际连接名和目录。Docker 还需要挂载配置文件。多个位置用英文逗号分隔，重启面板后生效。不要在此填写网盘密码。</p>
            : <p className="hint">将磁盘挂载到面板所在设备，在 <code>DUOBEI_ALLOWED_REPOS</code> 追加允许的目录，多个目录用英文逗号分隔。Docker 请先映射磁盘并填写容器内路径，重启面板后生效。</p>}
        </details>}
        {selected && (!cloud || locations.rcloneAvailable) && <LocationForm key={`${cloud}:${selected}`} root={selected}
          cloud={cloud} repos={repos} browsing={browsing} setBrowsing={setBrowsing} busy={busy} setBusy={setBusy} onSaved={onSaved} />}
      </>}
    </fieldset>
  </dialog>;
}

function LocationForm({ root, cloud, repos, browsing, setBrowsing, busy, setBusy, onSaved }: {
  browsing: boolean; setBrowsing: (open: boolean) => void;
  root: string; cloud: boolean; repos: RepoItem[]; busy: boolean;
  setBusy: (busy: boolean) => void; onSaved: (message: string) => void;
}) {
  const browseButton = useRef<HTMLButtonElement>(null);
  const wasBrowsing = useRef(false);
  useEffect(() => {
    if (!browsing && wasBrowsing.current) browseButton.current?.focus();
    wasBrowsing.current = browsing;
  }, [browsing]);
  function finishBrowsing(path?: string) {
    if (path !== undefined) {
      setUseRoot(!path);
      setFolder(path);
      setError('');
    }
    setBrowsing(false);
  }
  const [importing, setImporting] = useState(false);
  const [name, setName] = useState('');
  const [folder, setFolder] = useState('');
  const [useRoot, setUseRoot] = useState(false);
  const [password, setPassword] = useState('');
  const [confirm, setConfirm] = useState('');
  const [error, setError] = useState('');
  const windows = !cloud && root.includes('\\');
  const separator = windows ? '\\' : '/';
  const parts = (windows ? folder.replace(/\\/g, '/') : folder).split('/');
  const invalid = cloud ? !/^[\p{L}\p{N}_-][\p{L}\p{N}_. -]*$/u.test(folder) || /[ .]$/.test(folder)
    : parts.some(part => !part || part === '.' || part === '..' || /[:\\]/.test(part) || part !== part.trim());
  const destination = useRoot ? root : root.replace(/[/\\]$/, '') + separator + parts.join(separator);
  const locator = (cloud ? 'rclone:' : '') + destination;
  const duplicate = repos.find(r => r.locator === locator);
  const validFolder = useRoot || !invalid;

  function changeMode(value: boolean) {
    if (value === importing) return;
    setImporting(value); setPassword(''); setConfirm(''); setError('');
  }

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy || !validFolder || duplicate || !name.trim()) return;
    if (!importing && password !== confirm) { setError('两次输入的仓库密码不一致'); return; }
    setBusy(true);
    setError('');
    try {
      const result = await apiFetch<{ importedSnapshots?: number }>(importing ? '/repositories/imports' : '/repositories', {
        method: 'POST', idempotencyKey: newIdempotencyKey(), body: { name: name.trim(), locator, password },
      });
      onSaved(importing ? `已只读导入「${name.trim()}」，共 ${result.importedSnapshots ?? 0} 份快照` : `已创建「${name.trim()}」，可在仓库旁点「新建备份」`);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  if (browsing) return <RepositoryFolders root={root} cloud={cloud} repos={repos}
    onPick={finishBrowsing} onCancel={() => finishBrowsing()} />;

  return <form onSubmit={submit} onChange={() => setError('')}>
    <h3>2. 在这里添加仓库</h3>
    <div className="agent-method">
      <button type="button" aria-pressed={!importing} onClick={() => changeMode(false)}>新建仓库</button>
      <button type="button" aria-pressed={importing} onClick={() => changeMode(true)}>导入已有仓库</button>
    </div>
    <p className="hint">{importing ? '只读接入已有 Restic 仓库，不初始化、不修改原数据。' : '选择空目录，或填写一个新目录名。不会格式化磁盘。'}</p>
    <label>仓库名称<input placeholder="例如：网站异地备份" required value={name} onChange={e => setName(e.target.value)} /></label>
    {!cloud && <label className="agent-verify"><input type="checkbox" checked={useRoot} onChange={e => setUseRoot(e.target.checked)} />直接使用所选目录，不加子目录</label>}
    <div className="row repo-folder-input">
      {!useRoot && <label>仓库子目录<input className="compact" placeholder={cloud ? '例如：site' : '例如：site 或 sites/blog'} required value={folder} onChange={e => setFolder(e.target.value)} /></label>}
      <button className="btn secondary" ref={browseButton} type="button" onClick={() => setBrowsing(true)}>浏览目录</button>
    </div>
    {!validFolder && folder && <p className="hint" role="alert">{cloud ? '请填写单层目录名，以文字、数字、下划线或短横线开头，不含路径分隔符。' : '请填写相对目录，不能包含空路径段或上级目录。'}</p>}
    {validFolder && <div className="inset repo-preview">{importing ? '将从这里读取' : '将备份到这里'}<code>{destination}</code>
      {duplicate && <span role="alert">该位置已添加为「{duplicate.name}」，请选择其他目录。</span>}
    </div>}
    <label>{importing ? '原仓库密码' : '仓库密码（至少 8 位）'}
      <input type="password" autoComplete="new-password" required minLength={importing ? 1 : 8} value={password} onChange={e => setPassword(e.target.value)} />
    </label>
    {!importing && <label>确认仓库密码<input type="password" autoComplete="new-password" required value={confirm} onChange={e => setConfirm(e.target.value)} /></label>}
    <p className="hint">这是加密备份数据的 Restic 密码，不是设备或网盘的登录密码。请单独妥善保存。</p>
    {error && <div role="alert" className="banner warn">{error}</div>}
    <button className="btn block" type="submit" disabled={busy || !validFolder || !!duplicate || !name.trim()}>
      {busy ? '正在检查存储位置…' : importing ? '只读导入' : '创建仓库'}
    </button>
  </form>;
}
